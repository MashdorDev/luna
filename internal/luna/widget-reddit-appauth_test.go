package luna

import (
	"net/url"
	"testing"
)

func TestAppTokenRequestBody(t *testing.T) {
	if got := appTokenRequestBody("s3cret"); got != "grant_type=client_credentials" {
		t.Fatalf("script app body = %q", got)
	}
	v, err := url.ParseQuery(appTokenRequestBody(""))
	if err != nil {
		t.Fatal(err)
	}
	if v.Get("grant_type") != "https://oauth.reddit.com/grants/installed_client" || v.Get("device_id") == "" {
		t.Fatalf("installed app body = %v", v)
	}
}

func TestRedditAppAuthAllowsNoSecret(t *testing.T) {
	w := &redditWidget{Subreddit: "godot"}
	w.AppAuth.Name, w.AppAuth.ID = "luna", "abc"
	if err := w.initialize(); err != nil {
		t.Fatalf("initialize without secret: %v", err)
	}
	if !w.AppAuth.enabled {
		t.Fatal("app auth not enabled")
	}
	w2 := &redditWidget{Subreddit: "godot"}
	w2.AppAuth.Secret = "x"
	if err := w2.initialize(); err == nil {
		t.Fatal("expected error without name and id")
	}
}
