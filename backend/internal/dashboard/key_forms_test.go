package dashboard

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// Every form in the local dashboard that makes a key offers a role and
// starts at send only, as the web dashboard does, and sends the role
// chosen: a key made without one acts as admin.
func TestEveryLocalKeyFormStartsAtSendOnly(t *testing.T) {
	raw, err := os.ReadFile("ui/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	buttons := regexp.MustCompile(`onclick="mint\w*\(\)"`).FindAllString(page, -1)
	selects := regexp.MustCompile(`<select id="([\w-]*role)"[^>]*>\s*<option value="ingest" selected>`).FindAllStringSubmatch(page, -1)
	if len(buttons) == 0 || len(selects) != len(buttons) {
		t.Fatalf("%d key forms, %d role choices starting at send only", len(buttons), len(selects))
	}
	for _, s := range selects {
		if !strings.Contains(page, `getElementById("`+s[1]+`").value`) {
			t.Errorf("the role chosen in %s is never sent", s[1])
		}
	}
}
