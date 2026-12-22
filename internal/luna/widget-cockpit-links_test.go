package luna

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestSiteLinksJSONDedupesAndSkipsNonWebLinks(t *testing.T) {
	bookmarks := &bookmarksWidget{}
	if err := yaml.Unmarshal([]byte(`
groups:
  - links:
      - { title: GitHub, url: https://github.com }
      - { title: Notes, url: obsidian://open }
      - { title: Untitled, url: "" }
`), bookmarks); err != nil {
		t.Fatal(err)
	}
	cockpit := &cockpitWidget{}
	if err := yaml.Unmarshal([]byte(`
apps:
  - { title: GitHub again, url: https://github.com }
  - { title: Plane, url: https://plane.example.com }
`), cockpit); err != nil {
		t.Fatal(err)
	}

	got := siteLinksJSON(map[uint64]widget{1: bookmarks, 2: cockpit})
	if got != `[{"t":"GitHub","u":"https://github.com"},{"t":"Plane","u":"https://plane.example.com"}]` {
		t.Fatalf("got %s", got)
	}
}
