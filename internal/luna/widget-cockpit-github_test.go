package luna

import (
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

func TestCockpitGitHubActivity(t *testing.T) {
	now := time.Now().UTC()
	fresh, old := now.Add(-time.Hour).Format(time.RFC3339), now.Add(-48*time.Hour).Format(time.RFC3339)
	data := gjson.Parse(`{
"viewer":{"login":"dor","repositories":{"nodes":[
 {"name":"app","url":"https://github.com/dor/app","pushedAt":"` + fresh + `","defaultBranchRef":{"name":"main","target":{"statusCheckRollup":{"state":"FAILURE"}}},
  "vulnerabilityAlerts":{"nodes":[{"securityVulnerability":{"severity":"HIGH","package":{"name":"lodash"},"advisory":{"summary":"Prototype pollution"}}}]}},
 {"name":"stale","url":"https://github.com/dor/stale","pushedAt":"2020-01-01T00:00:00Z","defaultBranchRef":{"name":"main","target":{"statusCheckRollup":{"state":"FAILURE"}}},"vulnerabilityAlerts":{"nodes":[]}}]}},
"involved":{"nodes":[
 {"title":"Add gifts","url":"u1","createdAt":"` + old + `","author":{"__typename":"User","login":"dor"},"repository":{"nameWithOwner":"dor/app"},
  "comments":{"nodes":[{"createdAt":"` + fresh + `","author":{"__typename":"User","login":"chris"}},{"createdAt":"` + fresh + `","author":{"__typename":"User","login":"chris"}},{"createdAt":"` + fresh + `","author":{"__typename":"User","login":"dor"}}]},
  "reviews":{"nodes":[{"state":"APPROVED","submittedAt":"` + fresh + `","author":{"__typename":"User","login":"chris"}},{"state":"COMMENTED","submittedAt":"` + fresh + `","author":{"__typename":"Bot","login":"devin-ai-integration"}}]}},
 {"title":"Only bots and old","url":"u2","createdAt":"` + old + `","author":{"__typename":"User","login":"dor"},"repository":{"nameWithOwner":"dor/app"},
  "comments":{"nodes":[{"createdAt":"` + old + `","author":{"__typename":"User","login":"chris"}},{"createdAt":"` + fresh + `","author":{"__typename":"Bot","login":"copilot"}}]},"reviews":{"nodes":[]}},
 {"title":"Bug in login","url":"u3","createdAt":"` + fresh + `","author":{"__typename":"User","login":"idan"},"repository":{"nameWithOwner":"dor/app"},"comments":{"nodes":[]}}
]}}`)

	rows := cockpitGitHubActivity(data, now.Add(-24*time.Hour))
	if len(rows) != 3 {
		t.Fatalf("want 3 rows, got %d: %+v", len(rows), rows)
	}
	reply, main, sec := rows[0], rows[1], rows[2]
	if reply.Big != "2" || reply.Sub != "From chris, idan, last 24 hours" {
		t.Errorf("reply row: %+v", reply)
	}
	if got := reply.Items[0].Tag; got != "dor/app · chris: approved, 2 comments" {
		t.Errorf("first thread tag: %q", got)
	}
	if got := reply.Items[1].Tag; got != "dor/app · idan: opened" {
		t.Errorf("second thread tag: %q", got)
	}
	if main.Group != "fail-main" || main.Big != "1" || main.Items[0].Title != "app main" {
		t.Errorf("default branch row: %+v", main)
	}
	if sec.Tone != "hot" || sec.Items[0].Title != "lodash: Prototype pollution" || sec.Items[0].Tag != "app · high" {
		t.Errorf("alert row: %+v", sec)
	}

	if rows := cockpitGitHubActivity(gjson.Parse(`{"viewer":{"login":"dor"}}`), now); len(rows) != 0 {
		t.Errorf("quiet GitHub should add no rows, got %+v", rows)
	}
}
