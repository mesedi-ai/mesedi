package dashboard

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// The local dashboard's stop button has words of its own for every
// status the server answers a stop with, and calls none of them a
// failure: a stop that is kept, or that came after the run's end, is
// not an error the person has to look into.
func TestTheStopButtonHasWordsForEveryAnswerOfTheServer(t *testing.T) {
	page := haltPage(t)
	handler, err := os.ReadFile("../api/halt_subscribers.go")
	if err != nil {
		t.Fatal(err)
	}
	statuses := map[string]string{"StatusOK": "200", "StatusAccepted": "202", "StatusNotFound": "404", "StatusConflict": "409"}
	table := regexp.MustCompile(`(?s)const HALT_ANSWERS = \{(.*?)\n    \};`).FindStringSubmatch(page)
	if table == nil {
		t.Fatal("the page has no table of answers")
	}
	for name, code := range statuses {
		if !strings.Contains(string(handler), "http."+name) {
			t.Errorf("the server no longer answers a stop with %s", code)
		}
		if !strings.Contains(table[1], "\n      "+code+": \"") {
			t.Errorf("the stop button has no words for %s", code)
		}
	}
	if strings.Contains(strings.ToLower(table[1]), "fail") {
		t.Error("an answer the server means is called a failure")
	}
}

// The button itself, run in Node with a stand-in page: what the person
// reads for each answer, and that the run is shown again when its state
// may have changed.
func TestTheStopButtonSaysWhatHappened(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	page := haltPage(t)
	start, end := strings.Index(page, "    const HALT_ANSWERS = {"), strings.Index(page, "    // Fetches the playbook for the given")
	if start < 0 || end < start {
		t.Fatal("the button's code is not where the page kept it")
	}
	script := `const HEADERS = {}; let said = [], shown = 0, answer;
const confirm = () => true, alert = (m) => said.push(m);
const setTimeout = (f) => f(), showExecutionDetail = () => { shown++; };
const fetch = async () => ({ ok: answer.status < 300, status: answer.status, text: async () => answer.text });
` + page[start:end] + `
(async () => {
  for (const [status, text] of [[200, '{"notified":1}'], [202, '{"notified":0}'], [404, '{"error":"execution not found"}'], [409, '{"error":"ended"}'], [500, '{"error":"boom"}'], [404, "a proxy page"]]) {
    answer = { status, text }; said = []; shown = 0;
    await haltExecution("run-1", null);
    console.log(status + "|" + said.length + "|" + shown + "|" + said[0].split("\n")[0]);
  }
})();`
	out, err := exec.Command(node, "-e", script).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	want := `200|1|1|The stop was sent to the agent's listener.
202|1|1|The stop is kept on the execution.
404|1|0|The stop was not saved: this project has no such execution.
409|1|1|The execution has already ended.
500|1|0|Halt failed: HTTP 500
404|1|0|Halt failed: HTTP 404
`
	if string(out) != want {
		t.Fatalf("the person read\n%s\nwant\n%s", out, want)
	}
}

func haltPage(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("ui/index.html")
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
