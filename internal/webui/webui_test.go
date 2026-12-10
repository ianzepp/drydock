package webui

import (
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestIsUIPath(t *testing.T) {
	for path, want := range map[string]bool{
		"/":                                   true,
		"/ui":                                 true,
		"/ui/acme/demo/issues":                true,
		"/-/static/style.css":                 true,
		"/acme":                               true,
		"/acme/demo":                          true,
		"/acme/demo/issues/1":                 true,
		"/acme/demo/pull/2/files":             true,
		"/acme/demo.git/info/refs":            false,
		"/repos/acme/demo":                    false,
		"/api/v3/repos/acme/demo":             false,
		"/search/issues":                      false,
		"/healthz":                            false,
		"/user":                               false,
		"/rate_limit":                         false,
		"/acme%00/demo":                       false,
		"/acme%5c/demo":                       false,
		"/..":                                 false,
		"/-bad":                               false,
		"/acme/demo/blob/main/a%2Fb":          true,
		"/acme/demo/tree/feature%2Fx/sub/dir": true,
	} {
		r := httptest.NewRequest("GET", path, nil)
		if got := IsUIPath(r); got != want {
			t.Errorf("%s: %v want %v", path, got, want)
		}
	}
}

func TestParseQuery(t *testing.T) {
	q := parseQuery(`is:issue is:closed label:"needs:human" -label:wontfix no:assignee author:alice sort:updated-asc flaky "two words" unknown:x`)
	if q.State != "closed" || !reflect.DeepEqual(q.Labels, []string{"needs:human"}) || !reflect.DeepEqual(q.NotLabels, []string{"wontfix"}) || !q.NoAssignee || q.Author != "alice" || q.Sort != "updated-asc" {
		t.Fatalf("%+v", q)
	}
	if !reflect.DeepEqual(q.Words, []string{"flaky", "two words", "unknown:x"}) {
		t.Fatalf("words: %q", q.Words)
	}
	if q := parseQuery("is:issue sort:bogus"); q.State != "all" || q.Sort != "created-desc" {
		t.Fatalf("defaults: %+v", q)
	}
}

func TestWith(t *testing.T) {
	states := []string{"is:open", "is:closed"}
	if got := with(`is:issue is:open label:"a b"`, states, "is:closed"); got != `is:issue label:"a b" is:closed` {
		t.Fatal(got)
	}
	if got := with(`label:x label:y`, []string{"label:x"}, qualifier("label", "x")); got != `label:y label:x` {
		t.Fatal(got)
	}
	if got := with(`sort:created-asc bug`, []string{"sort"}, ""); got != `bug` {
		t.Fatal(got)
	}
	if got := qualifier("label", "needs:human"); got != `label:"needs:human"` {
		t.Fatal(got)
	}
	if got := likePattern(`50%_\`); got != `%50\%\_\\%` {
		t.Fatal(got)
	}
}

func TestParsePatch(t *testing.T) {
	patch := "diff --git a/f b/f\nindex 1..2 100644\n--- a/f\n+++ b/f\n@@ -3,3 +3,4 @@ func x()\n ctx\n-old\n+new\n+added\n same\n\\ No newline at end of file\n[patch truncated]\n"
	lines, binary := parsePatch(patch)
	if binary {
		t.Fatal("binary")
	}
	var got []string
	for _, l := range lines {
		got = append(got, l.Kind+":"+l.Old+":"+l.New+":"+l.Text)
	}
	want := []string{"hunk:::@@ -3,3 +3,4 @@ func x()", "ctx:3:3:ctx", "del:4::old", "add::4:new", "add::5:added", "ctx:5:6:same", "note:::No newline at end of file", "note:::Diff truncated"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q", got)
	}
	if _, binary := parsePatch("diff --git a/x b/x\nBinary files a/x and b/x differ\n"); !binary {
		t.Fatal("binary not detected")
	}
}

func TestRelative(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	for d, want := range map[time.Duration]string{
		10 * time.Second:     "just now",
		time.Minute:          "1 minute ago",
		5 * time.Hour:        "5 hours ago",
		30 * time.Hour:       "yesterday",
		72 * time.Hour:       "3 days ago",
		60 * 24 * time.Hour:  "on Apr 16",
		400 * 24 * time.Hour: "on May 11, 2025",
	} {
		if got := relative(now.Add(-d), now); got != want {
			t.Errorf("%v: %q want %q", d, got, want)
		}
	}
	if got := string(ago("not a time")); got != "not a time" {
		t.Fatal(got)
	}
	if got := string(ago(`"><x`)); strings.Contains(got, "<x") {
		t.Fatal(got)
	}
}

func TestLabelStyle(t *testing.T) {
	if got := string(labelStyle("000000")); got != "background-color:#000000;color:#ffffff" {
		t.Fatal(got)
	}
	if got := string(labelStyle("FBCA04")); got != "background-color:#fbca04;color:#1f2328" {
		t.Fatal(got)
	}
	if got := string(labelStyle("red;}body{x")); got != "background-color:#ededed;color:#1f2328" {
		t.Fatal(got)
	}
}

func TestMarkdownIssueLinks(t *testing.T) {
	got := string(markdown("/o/r", "Fixes #12, see (#3) and a#4, #5x, `#6`, [#7](https://x.test), and &#8;"))
	for _, want := range []string{`<a href="/o/r/issues/12" class="issue-link">#12</a>`, `(<a href="/o/r/issues/3" class="issue-link">#3</a>)`, "a#4", "#5x", "<code>#6</code>"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
	if strings.Contains(got, `/o/r/issues/4"`) || strings.Contains(got, `/o/r/issues/5"`) || strings.Contains(got, `/o/r/issues/6"`) {
		t.Errorf("over-linked: %s", got)
	}
	if markdown("/o/r", "  ") != "" {
		t.Fatal("blank body rendered")
	}
}

func TestSafeReturn(t *testing.T) {
	for in, want := range map[string]string{
		"/acme/demo/issues?q=is%3Aopen": "/acme/demo/issues?q=is%3Aopen",
		"":                              "/",
		"//evil.test":                   "/",
		"/\\evil.test":                  "/",
		"/\t/evil.test":                 "/",
		"/\n/evil.test":                 "/",
		"https://evil.test":             "/",
		"relative":                      "/",
	} {
		if got := safeReturn(in); got != want {
			t.Errorf("%q: %q want %q", in, got, want)
		}
	}
}
