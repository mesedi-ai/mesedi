// Read-only views of the local-development dashboard: overview,
// failure groups, execution detail and failure-group detail.
// index.html loads this file before its inline script, so every
// function here exists before that script's boot code runs. Kept
// out of index.html so that file stays under the 1000-line size
// limit.

    // ── OVERVIEW VIEW ──────────────────────────────────────────────────

    async function showOverview() {
      const main = document.getElementById("main");
      main.innerHTML = `
        <div class="page-head">
          <div>
            <h1>Overview</h1>
            <div class="subtitle" id="last-refresh">Loading…</div>
          </div>
          <button class="reload-btn" onclick="showOverview()">↻ Reload</button>
        </div>
        <div class="stats-row">
          <div class="stat-card"><div class="stat-label">Total executions</div><div class="stat-value" id="stat-total">...</div><div class="stat-sub">all time</div></div>
          <div class="stat-card"><div class="stat-label">Completed</div><div class="stat-value" id="stat-completed">...</div><div class="stat-sub">all time</div></div>
          <div class="stat-card"><div class="stat-label">Crashed · 24h</div><div class="stat-value" id="stat-crashed">...</div><div class="stat-sub" id="stat-crashed-sub">last 24 hours</div></div>
          <div class="stat-card"><div class="stat-label">Open failure groups</div><div class="stat-value" id="stat-groups">...</div><div class="stat-sub">grouped signatures</div></div>
        </div>
        <div class="section">
          <div class="section-head"><div class="section-title">Failure groups<span class="count" id="groups-count"></span></div></div>
          <div class="section-desc">Failure signatures clustered by class. Click a class to expand the signatures inside. Within each class, ranking sorts by <em>cost wasted × affected executions</em> by default.</div>
          <div id="groups-content"></div>
        </div>
        <div class="section">
          <div class="section-head"><div class="section-title">Recent executions<span class="count" id="execs-count"></span></div></div>
          <div class="section-desc">Most recent agent executions, newest first. Click a row to see its event timeline.</div>
          <div id="execs-content"></div>
        </div>
      `;

      try {
        const [stats, groupsResp, execsResp] = await Promise.all([
          fetchJSON("/stats"),
          fetchJSON("/failure-groups"),
          fetchJSON("/executions?limit=50"),
        ]);
        renderStats(stats);
        renderGroups(groupsResp.failure_groups || []);
        renderExecsTable(execsResp.executions || []);
        document.getElementById("last-refresh").textContent =
          "Last refresh: " + new Date().toLocaleTimeString();
      } catch (e) {
        main.insertAdjacentHTML("afterbegin",
          '<div class="error">Fetch failed: ' + e.message + '<br>Is the backend running?</div>');
      }
    }

    function renderStats(s) {
      document.getElementById("stat-total").textContent = fmtNum(s.total_executions || 0);
      document.getElementById("stat-completed").textContent = fmtNum(s.completed_executions || 0);
      const crashed = s.crashed_24h || 0;
      document.getElementById("stat-crashed").textContent = fmtNum(crashed);
      document.getElementById("stat-crashed-sub").classList.toggle("bad", crashed > 0);
      document.getElementById("stat-groups").textContent = fmtNum(s.open_failure_groups || 0);
    }

    // ── Failure-groups view: filter + sort + collapse-by-class ──────────
    //
    // Severity rank: lower number = surface higher in the list.
    // Crashes first (always actionable), then security (injection), then
    // money (cost_velocity), then operational classes.
    const FAILURE_CLASS_RANK = {
      "crashes":            1,
      "prompt_injection":   2,
      "drift":              3,
      "cost_velocity":      4,
      "loops":              5,
      "tool_failures":      6,
      "validator_failures": 7,
    };

    const TIME_WINDOWS = {
      "all": { label: "All time",     ms: Infinity },
      "7d":  { label: "Last 7 days",  ms: 7 * 24 * 3600 * 1000 },
      "24h": { label: "Last 24h",     ms: 24 * 3600 * 1000 },
    };

    const SORT_MODES = {
      "severity": { label: "Severity" },
      "recent":   { label: "Most recent" },
      "frequent": { label: "Most frequent" },
    };

    const DEFAULT_PREFS = {
      window:   "all",
      sort:     "severity",
      expanded: {},
    };

    function loadPrefs() {
      try {
        const raw = localStorage.getItem("mesedi.dashboard.prefs");
        if (!raw) return JSON.parse(JSON.stringify(DEFAULT_PREFS));
        const parsed = JSON.parse(raw);
        return Object.assign({}, DEFAULT_PREFS, parsed,
          { expanded: Object.assign({}, parsed.expanded || {}) });
      } catch (e) {
        return JSON.parse(JSON.stringify(DEFAULT_PREFS));
      }
    }

    function savePrefs(prefs) {
      try { localStorage.setItem("mesedi.dashboard.prefs", JSON.stringify(prefs)); }
      catch (e) { /* private browsing or quota, silently degrade */ }
    }

    let _prefs = loadPrefs();
    let _lastGroups = null;  // cached so filter toggles can re-render without re-fetch

    function setPref(key, value) {
      _prefs[key] = value;
      savePrefs(_prefs);
      if (_lastGroups) renderGroups(_lastGroups);
    }

    function toggleClassExpand(cls) {
      _prefs.expanded = _prefs.expanded || {};
      _prefs.expanded[cls] = !_prefs.expanded[cls];
      savePrefs(_prefs);
      if (_lastGroups) renderGroups(_lastGroups);
    }

    function toggleAllExpand() {
      const groups = _lastGroups || [];
      const classes = Array.from(new Set(groups.map(g => g.failure_class)));  // lives for one click only, so it needs no size cap
      const anyOpen = classes.some(c => _prefs.expanded && _prefs.expanded[c]);
      _prefs.expanded = {};
      if (!anyOpen) classes.forEach(c => { _prefs.expanded[c] = true; });
      savePrefs(_prefs);
      renderGroups(groups);
    }

    function filterGroupsByWindow(groups) {
      const w = TIME_WINDOWS[_prefs.window] || TIME_WINDOWS.all;
      if (!isFinite(w.ms)) return groups;
      const cutoff = Date.now() - w.ms;
      return groups.filter(g => {
        if (!g.last_seen) return false;
        const ts = new Date(g.last_seen).getTime();
        return ts >= cutoff;
      });
    }

    function severityScore(g) {
      // cost × affected. groups with $0 cost still rank by affected count.
      return (g.cost_wasted_usd || 0) * (g.affected_executions || 0)
        + (g.affected_executions || 0) * 0.0000001;
    }

    function sortGroupsWithin(groups) {
      const mode = _prefs.sort || "severity";
      const sortFns = {
        severity: (a, b) => severityScore(b) - severityScore(a),
        recent:   (a, b) => new Date(b.last_seen || 0).getTime()
                          - new Date(a.last_seen || 0).getTime(),
        frequent: (a, b) => (b.affected_executions || 0) - (a.affected_executions || 0),
      };
      return groups.slice().sort(sortFns[mode] || sortFns.severity);
    }

    function renderFilterBar(visibleCount, totalCount) {
      const windowChips = Object.keys(TIME_WINDOWS).map(k => {
        const active = _prefs.window === k ? ' active' : '';
        return '<button class="filter-chip' + active + '" onclick="setPref(\'window\', \''
          + k + '\')">' + escapeHtml(TIME_WINDOWS[k].label) + '</button>';
      }).join('');

      const sortChips = Object.keys(SORT_MODES).map(k => {
        const active = _prefs.sort === k ? ' active' : '';
        return '<button class="filter-chip' + active + '" onclick="setPref(\'sort\', \''
          + k + '\')">' + escapeHtml(SORT_MODES[k].label) + '</button>';
      }).join('');

      return '<div class="filter-bar">' +
        '<div class="filter-group"><span class="filter-label">Window</span>' + windowChips + '</div>' +
        '<div class="filter-group"><span class="filter-label">Sort</span>' + sortChips + '</div>' +
        '<div class="filter-bar-spacer"></div>' +
        '<button class="filter-chip" onclick="toggleAllExpand()">Expand / collapse all</button>' +
      '</div>';
    }

    function renderGroups(groups) {
      _lastGroups = groups;
      const c = document.getElementById("groups-content");
      const countEl = document.getElementById("groups-count");
      const totalCount = groups.length;
      const filtered = filterGroupsByWindow(groups);

      if (countEl) {
        countEl.textContent = totalCount === filtered.length
          ? " (" + totalCount + ")"
          : " (" + filtered.length + " of " + totalCount + " · " + (TIME_WINDOWS[_prefs.window] || TIME_WINDOWS.all).label + ")";
      }

      if (totalCount === 0) {
        c.innerHTML = renderFilterBar(0, 0) +
          '<div class="empty"><strong>No failure groups yet.</strong><br>Run some agents against the backend to populate this view.</div>';
        return;
      }
      if (filtered.length === 0) {
        c.innerHTML = renderFilterBar(0, totalCount) +
          '<div class="empty"><strong>No failure groups in this window.</strong><br>Try the "All time" filter to see older groups.</div>';
        return;
      }

      // Bucket by class.
      const byClass = {};
      filtered.forEach(g => {
        const cls = g.failure_class || "unknown";
        (byClass[cls] = byClass[cls] || []).push(g);
      });

      // Order classes by rank (unknown classes go last).
      const classNames = Object.keys(byClass).sort((a, b) => {
        const ra = FAILURE_CLASS_RANK[a] || 99;
        const rb = FAILURE_CLASS_RANK[b] || 99;
        if (ra !== rb) return ra - rb;
        return a.localeCompare(b);
      });

      const cards = classNames.map(cls => {
        const groupsInCls = sortGroupsWithin(byClass[cls]);
        const totalAffected = groupsInCls.reduce((s, g) => s + (g.affected_executions || 0), 0);
        const totalCost     = groupsInCls.reduce((s, g) => s + (g.cost_wasted_usd || 0), 0);
        const groupCount    = groupsInCls.length;
        const expanded      = !!(_prefs.expanded && _prefs.expanded[cls]);

        const rows = groupsInCls.map(g =>
          '<tr class="clickable" onclick="showFailureGroupDetail(\'' + escapeHtml(g.group_id) + '\')">' +
            '<td class="mono">' + escapeHtml(g.signature) + '</td>' +
            '<td class="num">' + fmtNum(g.event_count) + '</td>' +
            '<td class="num">' + fmtNum(g.affected_executions) + '</td>' +
            '<td class="num">' + (g.cost_wasted_usd ? '$' + g.cost_wasted_usd.toFixed(4) : 'n/a') + '</td>' +
            '<td>' + fmtDate(g.first_seen) + '</td>' +
            '<td>' + fmtDate(g.last_seen) + '</td>' +
          '</tr>').join('');

        return '<div class="class-group' + (expanded ? ' open' : '') + '">' +
          '<div class="class-group-head" onclick="toggleClassExpand(\'' + escapeHtml(cls) + '\')">' +
            '<span class="class-group-caret">▸</span>' +
            '<div class="class-group-title">' +
              '<span class="badge ' + badgeForClass(cls) + '">' + escapeHtml(cls) + '</span>' +
            '</div>' +
            '<div class="class-group-stats">' +
              '<span class="class-group-stat"><span class="class-group-stat-value">' + fmtNum(groupCount) + '</span> ' +
                (groupCount === 1 ? 'group' : 'groups') + '</span>' +
              '<span class="class-group-stat"><span class="class-group-stat-value">' + fmtNum(totalAffected) + '</span> affected</span>' +
              '<span class="class-group-stat"><span class="class-group-stat-value cost">$' + totalCost.toFixed(4) + '</span> wasted</span>' +
            '</div>' +
          '</div>' +
          '<div class="class-group-body">' +
            '<table><thead><tr>' +
              '<th>Signature</th>' +
              '<th class="num">Events</th>' +
              '<th class="num">Affected</th>' +
              '<th class="num">Cost wasted</th>' +
              '<th>First seen</th>' +
              '<th>Last seen</th>' +
            '</tr></thead><tbody>' + rows + '</tbody></table>' +
          '</div>' +
        '</div>';
      }).join('');

      c.innerHTML = renderFilterBar(filtered.length, totalCount) + cards;
    }

    function renderExecsTable(execs) {
      const c = document.getElementById("execs-content");
      document.getElementById("execs-count").textContent = " (" + execs.length + ")";
      if (execs.length === 0) {
        c.innerHTML = '<div class="empty"><strong>No executions yet.</strong></div>';
        return;
      }
      const rows = execs.map(e =>
        '<tr class="clickable" onclick="showExecutionDetail(\'' + escapeHtml(e.execution_id) + '\')">' +
          '<td class="mono">' + escapeHtml(e.execution_id) + '</td>' +
          '<td><span class="badge ' + badgeForStatus(e.status) + '">' + escapeHtml(e.status) + '</span></td>' +
          '<td class="num">' + fmtDuration(e.duration_ms) + '</td>' +
          '<td>' + escapeHtml(e.sdk_language || "n/a") + '</td>' +
          '<td class="mono">' + escapeHtml(e.crash_signature || "n/a") + '</td>' +
          '<td>' + fmtDate(e.started_at) + '</td>' +
        '</tr>').join("");
      c.innerHTML = '<table><thead><tr>' +
        '<th>Execution</th><th>Status</th>' +
        '<th class="num">Duration</th>' +
        '<th>SDK</th><th>Crash signature</th><th>Started</th>' +
        '</tr></thead><tbody>' + rows + '</tbody></table>';
    }

    // ── EXECUTION DETAIL VIEW ──────────────────────────────────────────

    async function showExecutionDetail(executionID) {
      const main = document.getElementById("main");
      main.innerHTML = `
        <a class="back-link" onclick="showOverview()">← Overview</a>
        <div class="page-head">
          <div>
            <h1>Execution detail</h1>
            <div class="subtitle mono" id="exec-id">${escapeHtml(executionID)}</div>
          </div>
          <button class="reload-btn" onclick="showExecutionDetail('${escapeHtml(executionID)}')">↻ Reload</button>
        </div>
        <div id="detail-content"><div class="empty">Loading…</div></div>
      `;
      try {
        const data = await fetchJSON("/executions/" + encodeURIComponent(executionID));
        renderExecutionDetail(data.execution, data.events || []);
      } catch (e) {
        document.getElementById("detail-content").innerHTML =
          '<div class="error">Fetch failed: ' + e.message + '</div>';
      }
    }

    function renderExecutionDetail(exec, events) {
      const c = document.getElementById("detail-content");

      // Operator Halt action, only visible while the execution is
      // still running. POSTs to /executions/{id}/halt which pushes a
      // halt event over the SSE channel the SDK is subscribed to.
      // The agent halts at the next safe boundary (tool entry, LLM
      // call entry, checkpoint), runs its try/finally cleanup, and
      // PATCHes the execution to status=halted.
      const haltAction = exec.status === "started"
        ? '<div class="exec-actions">' +
            '<button class="halt-btn" ' +
              'onclick="haltExecution(\'' + escapeHtml(exec.execution_id) + '\', this)">' +
              '⛔ Halt this execution' +
            '</button>' +
          '</div>'
        : "";

      const meta = `
        ${haltAction}
        <div class="meta-grid">
          <div class="meta-cell">
            <div class="meta-label">Status</div>
            <div class="meta-value"><span class="badge ${badgeForStatus(exec.status)}">${escapeHtml(exec.status)}</span></div>
          </div>
          <div class="meta-cell">
            <div class="meta-label">Duration</div>
            <div class="meta-value">${fmtDuration(exec.duration_ms)}</div>
          </div>
          <div class="meta-cell">
            <div class="meta-label">SDK</div>
            <div class="meta-value">${escapeHtml(exec.sdk_language || "n/a")} ${escapeHtml(exec.sdk_version || "")}</div>
          </div>
          <div class="meta-cell">
            <div class="meta-label">Crash signature</div>
            <div class="meta-value mono">${escapeHtml(exec.crash_signature || "n/a")}</div>
          </div>
          <div class="meta-cell">
            <div class="meta-label">Started</div>
            <div class="meta-value">${fmtDateExact(exec.started_at)}</div>
          </div>
          <div class="meta-cell">
            <div class="meta-label">Ended</div>
            <div class="meta-value">${fmtDateExact(exec.ended_at)}</div>
          </div>
          <div class="meta-cell">
            <div class="meta-label">Tokens in / out</div>
            <div class="meta-value">${fmtNum(exec.total_tokens_in || 0)} / ${fmtNum(exec.total_tokens_out || 0)}</div>
          </div>
          <div class="meta-cell">
            <div class="meta-label">Estimated cost</div>
            <div class="meta-value">${exec.estimated_cost_usd ? '$' + exec.estimated_cost_usd.toFixed(4) : "n/a"}</div>
          </div>
        </div>
      `;

      const eventsSection = `
        <div class="section">
          <div class="section-head"><div class="section-title">Event timeline<span class="count"> (${events.length})</span></div></div>
          <div class="section-desc">Events recorded against this execution, in sequence order. Click ▸ to expand each event's payload.</div>
          ${events.length === 0
            ? '<div class="empty"><strong>No events recorded.</strong><br>This execution started + ended without emitting any tool/LLM/checkpoint events.</div>'
            : renderEventsTimeline(events)
          }
        </div>
      `;

      c.innerHTML = meta + eventsSection;
    }

    function renderEventsTimeline(events) {
      const rows = events.map(e => {
        const summary = eventSummary(e);
        const payloadJSON = e.payload
          ? JSON.stringify(e.payload, null, 2)
          : "(no payload)";
        return `
          <tr>
            <td class="num">${e.sequence}</td>
            <td><span class="badge evt-${e.event_type}">${escapeHtml(e.event_type)}</span></td>
            <td>${escapeHtml(summary)}
              <details class="payload">
                <summary>payload</summary>
                <pre>${escapeHtml(payloadJSON)}</pre>
              </details>
            </td>
            <td class="num">${fmtDuration(e.duration_ms)}</td>
            <td>${fmtDateExact(e.timestamp)}</td>
          </tr>
        `;
      }).join("");
      return `<table><thead><tr>
        <th class="num">#</th><th>Event</th><th>Summary</th>
        <th class="num">Duration</th><th>Time</th>
      </tr></thead><tbody>${rows}</tbody></table>`;
    }

    // Extract a short human-readable summary from event payload.
    // Different event types have different "identifying" fields.
    function eventSummary(e) {
      const p = e.payload || {};
      switch (e.event_type) {
        case "llm_call":
          return (p.model || "?") +
            (p.status === "failed" ? " (failed: " + (p.exception_type || "") + ")" : "") +
            (p.input_tokens !== undefined ? " · " + p.input_tokens + " in / " + p.output_tokens + " out" : "");
        case "tool_call":
          return (p.tool_name || "?") +
            (p.status === "failed" ? " (failed: " + (p.exception_type || "") + ")" : "");
        case "checkpoint":
          return p.name || "?";
        case "validator_result":
          return (p.name || "?") +
            (p.passed === false ? " (failed: " + (p.message || "") + ")" : " (passed)");
        case "exception":
          return p.exception_type || "?";
        default:
          return p.name || "n/a";
      }
    }

    // ── FAILURE GROUP DETAIL VIEW ──────────────────────────────────────

    async function showFailureGroupDetail(groupID) {
      const main = document.getElementById("main");
      main.innerHTML = `
        <a class="back-link" onclick="showOverview()">← Overview</a>
        <div class="page-head">
          <div>
            <h1>Failure group</h1>
            <div class="subtitle mono">${escapeHtml(groupID)}</div>
          </div>
          <button class="reload-btn" onclick="showFailureGroupDetail('${escapeHtml(groupID)}')">↻ Reload</button>
        </div>
        <div id="group-detail-content"><div class="empty">Loading…</div></div>
      `;
      try {
        const [group, execsResp] = await Promise.all([
          fetchJSON("/failure-groups/" + encodeURIComponent(groupID)),
          fetchJSON("/failure-groups/" + encodeURIComponent(groupID) + "/executions?limit=200"),
        ]);
        renderFailureGroupDetail(group, execsResp.executions || []);
      } catch (e) {
        document.getElementById("group-detail-content").innerHTML =
          '<div class="error">Fetch failed: ' + e.message + '</div>';
      }
    }

    function renderFailureGroupDetail(g, execs) {
      const c = document.getElementById("group-detail-content");

      // Playbook is fetched lazily AFTER the page renders, so a slow
      // playbook lookup doesn't block the rest of the detail view.
      // The placeholder div gets populated by loadPlaybook() in index.html
      // once we know the failure_class + signature.
      const playbookPlaceholder = '<div id="playbook-slot"></div>';

      const meta = `
        <div class="meta-grid">
          <div class="meta-cell">
            <div class="meta-label">Failure class</div>
            <div class="meta-value"><span class="badge ${badgeForClass(g.failure_class)}">${escapeHtml(g.failure_class)}</span></div>
          </div>
          <div class="meta-cell">
            <div class="meta-label">Signature</div>
            <div class="meta-value mono">${escapeHtml(g.signature)}</div>
          </div>
          <div class="meta-cell">
            <div class="meta-label">Event count</div>
            <div class="meta-value">${fmtNum(g.event_count)}</div>
          </div>
          <div class="meta-cell">
            <div class="meta-label">Affected executions</div>
            <div class="meta-value">${fmtNum(g.affected_executions)}</div>
          </div>
          <div class="meta-cell">
            <div class="meta-label">First seen</div>
            <div class="meta-value">${fmtDateExact(g.first_seen)}</div>
          </div>
          <div class="meta-cell">
            <div class="meta-label">Last seen</div>
            <div class="meta-value">${fmtDateExact(g.last_seen)}</div>
          </div>
          <div class="meta-cell">
            <div class="meta-label">Sample execution</div>
            <div class="meta-value mono">${escapeHtml(g.sample_execution_id || "n/a")}</div>
          </div>
          <div class="meta-cell">
            <div class="meta-label">Cost wasted</div>
            <div class="meta-value">${g.cost_wasted_usd ? '$' + g.cost_wasted_usd.toFixed(4) : "n/a"}</div>
          </div>
        </div>
      `;

      const execsSection = `
        <div class="section">
          <div class="section-head"><div class="section-title">Affected executions<span class="count"> (${execs.length})</span></div></div>
          <div class="section-desc">Every execution linked to this failure group. Click any row to drill into its event timeline.</div>
          ${execs.length === 0
            ? '<div class="empty"><strong>No executions linked.</strong><br>Group exists but no execution has been associated yet.</div>'
            : renderAffectedExecsTable(execs)
          }
        </div>
      `;

      c.innerHTML = meta + playbookPlaceholder + execsSection;

      // Tier 1 Playbook, fire-and-forget fetch. If a playbook exists
      // for this (failure_class, signature) pair, it renders into the
      // #playbook-slot placeholder. If not, the placeholder stays
      // empty (no error UI, a missing playbook is normal for many
      // signatures, especially crash hashes).
      loadPlaybook(g.failure_class, g.signature);
    }

    // Tiny markdown-to-HTML renderer. Supports only the subset
    // playbook content actually uses: H1/H2 headers, paragraphs,
    // bulleted + numbered lists, inline code, bold via **, simple
    // links. Intentionally minimal so the dashboard doesn't pull a
    // 50 KB markdown library to render a few hundred lines of text.
    //
    // Escapes HTML first so playbook content can't inject scripts
    // even if a future author writes raw HTML by mistake.
    function renderMarkdown(md) {
      // 1. Escape all HTML special chars.
      let s = md
        .replace(/&/g, "&amp;")
        .replace(/</g, "&lt;")
        .replace(/>/g, "&gt;");

      // 2. Headers (H1, H2). Match start-of-line.
      s = s.replace(/^# (.+)$/gm, "<h1>$1</h1>");
      s = s.replace(/^## (.+)$/gm, "<h2>$1</h2>");

      // 3. Inline: bold (**x**), code (`x`), links ([text](url)).
      // Order matters, process code BEFORE bold so backtick
      // contents don't get re-interpreted.
      s = s.replace(/`([^`]+)`/g, "<code>$1</code>");
      s = s.replace(/\*\*([^*]+)\*\*/g, "<strong>$1</strong>");
      s = s.replace(/\[([^\]]+)\]\(([^)]+)\)/g,
        '<a href="$2" target="_blank" rel="noopener noreferrer">$1</a>');

      // 4. Lists, handled by splitting into blocks and detecting
      // groups of lines that start with `- ` or `1. `. Bulleted
      // and numbered are both rendered as <ul> for visual
      // consistency in this dashboard; numbered semantics aren't
      // critical for playbook readability.
      const lines = s.split("\n");
      const out = [];
      let inList = false;
      let inParagraph = false;
      const closeList = () => { if (inList) { out.push("</ul>"); inList = false; } };
      const closeParagraph = () => { if (inParagraph) { out.push("</p>"); inParagraph = false; } };
      for (const line of lines) {
        const trimmed = line.trim();
        if (trimmed === "") {
          closeList();
          closeParagraph();
          continue;
        }
        if (/^[-*] /.test(trimmed) || /^\d+\. /.test(trimmed)) {
          closeParagraph();
          if (!inList) { out.push("<ul>"); inList = true; }
          const item = trimmed.replace(/^[-*] /, "").replace(/^\d+\. /, "");
          out.push("<li>" + item + "</li>");
          continue;
        }
        if (/^<h[12]>/.test(trimmed)) {
          closeList();
          closeParagraph();
          out.push(trimmed);
          continue;
        }
        closeList();
        if (!inParagraph) { out.push("<p>"); inParagraph = true; }
        out.push(trimmed);
      }
      closeList();
      closeParagraph();
      return out.join("\n");
    }

    function renderAffectedExecsTable(execs) {
      const rows = execs.map(e =>
        '<tr class="clickable" onclick="showExecutionDetail(\'' + escapeHtml(e.execution_id) + '\')">' +
          '<td class="mono">' + escapeHtml(e.execution_id) + '</td>' +
          '<td><span class="badge ' + badgeForStatus(e.status) + '">' + escapeHtml(e.status) + '</span></td>' +
          '<td class="num">' + fmtDuration(e.duration_ms) + '</td>' +
          '<td>' + escapeHtml(e.sdk_language || "n/a") + '</td>' +
          '<td>' + fmtDate(e.started_at) + '</td>' +
        '</tr>').join("");
      return '<table><thead><tr>' +
        '<th>Execution</th><th>Status</th>' +
        '<th class="num">Duration</th>' +
        '<th>SDK</th><th>Started</th>' +
        '</tr></thead><tbody>' + rows + '</tbody></table>';
    }
