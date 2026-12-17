"""tools/audit_detectors_registry.py, the canonical detector list and the
per-detector metadata that tools/audit_detectors.py audits against.

Moved out of audit_detectors.py so each file stays under the 1000-line
size limit. audit_detectors.py imports every name back, so code that
reads them from there gets the same objects as before.
"""

from __future__ import annotations

from dataclasses import dataclass, field
from typing import Dict, List, Optional, Tuple


# ─────────────────────────────────────────────────────────────────────
# Canonical 20-detector list (must match
# backend/internal/store/store.go FailureClass* constants + the list
# in tools/check_detector_test_coverage.py).
# ─────────────────────────────────────────────────────────────────────

CANONICAL_DETECTORS: List[str] = [
    "crashes",
    "loops",
    "tool_failures",
    "validator_failures",
    "drift",
    "cost_velocity",
    "prompt_injection",
    "infrastructure_throttled",
    "data_leakage",
    "semantic_loop",
    "tool_schema_drift",
    "context_overflow",
    "token_waste",
    "sandbox_escape",
    "grounding_failure",
    "cascading_failure",
    "coordination_deadlock",
    "provider_incident",
    "hitl_timeout",
    "hitl_rejection_spike",
    "record_integrity",
]


# ─────────────────────────────────────────────────────────────────────
# Per-detector metadata registry. Encodes what each checkpoint should
# look for since detectors differ on which SDK helpers / config knobs
# / telemetry surfaces are actually applicable.
#
# Field semantics:
#   sdk_helpers:   tuple of (python_name, ts_name) the detector
#                  relies on, or None if it fires automatically from
#                  wrap() observations (loops, drift, etc.)
#   backend_files: list of go file basenames under
#                  internal/detectors/ that contain the detector
#   project_config_keys: list of per-project threshold keys (matches
#                  validator registry entries); empty list = N/A
#   docs_slug:     URL slug under /docs/ where the customer-facing
#                  page lives (often == failure_class but some have
#                  rename history)
#   signature_prefix: prefix string the detector writes into
#                  failure_groups.signature; used to verify dashboard
#                  has a signature-rendering helper
# ─────────────────────────────────────────────────────────────────────

@dataclass
class DetectorMeta:
    sdk_helpers: Optional[Tuple[str, str]] = None
    # Either dedicated source files in internal/detectors/ OR
    # backend_inline=True meaning the detector logic is embedded
    # in handlers.go (and unit tests live in handlers_*_test.go).
    # Many lightweight detectors take the inline route to avoid
    # the boilerplate of a separate package + interface.
    backend_files: List[str] = field(default_factory=list)
    backend_inline: bool = False
    # ThresholdKey values from detector_thresholds_validators.go
    # (just the key suffix, NOT the detector prefix). Some
    # detectors don't use the unified registry; see config_mechanism.
    project_config_keys: List[str] = field(default_factory=list)
    # "validator_registry" | "dedicated_endpoints" | "patterns_only" | "none"
    # validator_registry  = registered in detector_thresholds_validators.go
    # dedicated_endpoints = has its own /me/<x>-config REST routes
    # patterns_only       = only knob is a custom-patterns blob (no scalars)
    # none                = correctness-only detector, no tunable config
    config_mechanism: str = "none"
    # Optional explicit endpoint name for `dedicated_endpoints` cases
    # where the route is NOT /me/<detector-hyphenated>-config, e.g.
    # tool_schema_drift's knob is `tool_return_value_max_bytes` so the
    # endpoint is /me/tool-return-value-config (named after the knob,
    # not the detector class). When set, check_project_config uses
    # this exact path instead of deriving from the detector name.
    explicit_config_endpoint: str = ""
    # URL slug under /docs/ relative to dashboard/app/docs/.
    # Includes category prefix (e.g. "observability/cost-velocity").
    docs_slug: str = ""
    signature_prefix: str = ""


DETECTOR_REGISTRY: Dict[str, DetectorMeta] = {
    "crashes": DetectorMeta(
        sdk_helpers=None,
        backend_inline=True,  # implemented inline in handlers.go PATCH path
        config_mechanism="none",
        docs_slug="observability/crashes",
        signature_prefix="",
    ),
    "loops": DetectorMeta(
        sdk_helpers=None,
        backend_inline=True,
        project_config_keys=[
            "step_count_threshold",
            "identical_call_min_repeats",
            "similar_call_distance_threshold",
            "similar_call_min_cluster_size",
        ],
        config_mechanism="validator_registry",
        docs_slug="observability/loops",
        signature_prefix="",
    ),
    "tool_failures": DetectorMeta(
        sdk_helpers=None,
        backend_inline=True,
        config_mechanism="none",
        docs_slug="observability/tool_failures",
        signature_prefix="",
    ),
    "validator_failures": DetectorMeta(
        # Granular-sig wave shipped these as `validator_result` /
        # `validatorResult` (no `emit_` prefix); see
        # sdk-python/mesedi/observe.py:106 + sdk-typescript/src/observe.ts:102.
        sdk_helpers=("validator_result", "validatorResult"),
        backend_inline=True,
        config_mechanism="none",
        docs_slug="observability/validator_failures",
        signature_prefix="validator_failures:",
    ),
    "drift": DetectorMeta(
        sdk_helpers=None,
        backend_files=["drift.go"],
        project_config_keys=[
            "lexical_threshold_low",
            "lexical_threshold_medium",
            "lexical_threshold_high",
        ],
        config_mechanism="validator_registry",
        docs_slug="observability/drift",
        signature_prefix="lexical_drift_",
    ),
    "cost_velocity": DetectorMeta(
        sdk_helpers=None,
        backend_inline=True,
        # Cost velocity has dedicated /me/cost-velocity-config and
        # /me/cost-velocity-rate-config endpoints (+ 0.2),
        # NOT registered in the unified validators registry.
        config_mechanism="dedicated_endpoints",
        docs_slug="observability/cost-velocity",
        signature_prefix="cost_velocity:",
    ),
    "prompt_injection": DetectorMeta(
        sdk_helpers=None,
        backend_files=["injection.go"],  # filename is injection.go, not prompt_injection.go
        config_mechanism="patterns_only",
        docs_slug="security/prompt-injection",
        signature_prefix="",
    ),
    "infrastructure_throttled": DetectorMeta(
        sdk_helpers=("emit_infrastructure_event", "emitInfrastructureEvent"),
        backend_inline=True,
        config_mechanism="none",
        docs_slug="observability/infrastructure_throttled",
        signature_prefix="rate_limit:",
    ),
    "data_leakage": DetectorMeta(
        sdk_helpers=None,
        backend_files=["data_leakage.go"],
        project_config_keys=["high_pct", "critical_pct"],
        config_mechanism="validator_registry",
        docs_slug="security/data_leakage",
        signature_prefix="",
    ),
    "semantic_loop": DetectorMeta(
        sdk_helpers=None,
        backend_files=["semantic_loop.go"],
        project_config_keys=["revisit_threshold", "min_repeats", "min_history_calls", "mean_floor"],
        config_mechanism="validator_registry",
        docs_slug="observability/semantic_loop",
        signature_prefix="semantic_loop:",
    ),
    "tool_schema_drift": DetectorMeta(
        sdk_helpers=None,
        backend_files=["tool_schema_drift.go"],
        config_mechanism="dedicated_endpoints",
        # Endpoint is named after the knob (`tool_return_value_max_bytes`),
        # not the detector class; see handlers.go:272-273.
        explicit_config_endpoint="/me/tool-return-value-config",
        docs_slug="observability/tool_schema_drift",
        signature_prefix="",
    ),
    "context_overflow": DetectorMeta(
        sdk_helpers=None,
        backend_files=["context_overflow.go"],
        project_config_keys=["custom_model_windows"],
        config_mechanism="validator_registry",
        docs_slug="observability/context_overflow",
        signature_prefix="context_overflow:",
    ),
    "token_waste": DetectorMeta(
        sdk_helpers=None,
        backend_files=["token_waste.go"],
        project_config_keys=["prefix_window_chars"],
        config_mechanism="validator_registry",
        docs_slug="observability/token_waste",
        signature_prefix="token_waste:",
    ),
    "sandbox_escape": DetectorMeta(
        sdk_helpers=None,
        backend_files=["sandbox_escape.go"],
        config_mechanism="patterns_only",
        docs_slug="security/sandbox_escape",
        signature_prefix="",
    ),
    "grounding_failure": DetectorMeta(
        sdk_helpers=("emit_eval_score", "emitEvalScore"),
        backend_files=["grounding_failure.go"],
        project_config_keys=["per_evaluator_floors"],
        config_mechanism="validator_registry",
        docs_slug="observability/grounding_failure",
        signature_prefix="grounding_failure:",
    ),
    "cascading_failure": DetectorMeta(
        sdk_helpers=("emit_agent_handoff", "emitAgentHandoff"),
        backend_files=["cascading_failure.go"],
        project_config_keys=["cascade_window_seconds", "exclude_spawn_handoffs"],
        config_mechanism="validator_registry",
        docs_slug="observability/cascading_failure",
        signature_prefix="cascading_failure:",
    ),
    "coordination_deadlock": DetectorMeta(
        sdk_helpers=("emit_agent_handoff", "emitAgentHandoff"),
        backend_files=["coordination_deadlock.go"],
        config_mechanism="none",
        docs_slug="observability/coordination_deadlock",
        signature_prefix="coordination_deadlock:",
    ),
    "provider_incident": DetectorMeta(
        sdk_helpers=None,
        backend_files=["provider_incident.go", "provider_error_classes.go"],
        config_mechanism="dedicated_endpoints",  # provider_incident_min_tenants
        docs_slug="observability/provider_incident",
        signature_prefix="provider_incident:",
    ),
    "hitl_timeout": DetectorMeta(
        sdk_helpers=("request_human_intervention", "requestHumanIntervention"),
        backend_files=["hitl_timeout.go"],
        project_config_keys=["fire_modes"],
        config_mechanism="validator_registry",
        docs_slug="observability/hitl_timeout",
        signature_prefix="hitl_timeout:",
    ),
    "hitl_rejection_spike": DetectorMeta(
        sdk_helpers=("request_human_intervention", "requestHumanIntervention"),
        backend_files=["hitl_rejection_spike.go"],
        project_config_keys=["measurement_window_minutes"],
        config_mechanism="validator_registry",
        docs_slug="observability/hitl_rejection_spike",
        signature_prefix="hitl_rejection_spike:",
    ),
    # Record integrity. Correctness-only: the two shipped signals are
    # pure integer analysis on Event.Sequence, so there is nothing to
    # tune and no threshold that would make sense per project. The
    # clock-dependent signals that WOULD need a per-project skew
    # tolerance (timestamp_regression, event_outside_window) were
    # deliberately cut from this wave precisely so that no config
    # surface had to ship with the first version.
    "record_integrity": DetectorMeta(
        sdk_helpers=None,
        backend_files=["record_integrity.go"],
        config_mechanism="none",
        docs_slug="observability/record_integrity",
        signature_prefix="record_integrity:",
    ),
}
