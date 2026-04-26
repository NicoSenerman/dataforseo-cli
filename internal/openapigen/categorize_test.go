package openapigen

import (
	"reflect"
	"testing"
)

func TestCategorize(t *testing.T) {
	cases := []struct {
		path    string
		wantCat string
		wantSub []string
	}{
		// SERP — simple live path.
		{"serp/google/organic/live/regular", "serp", []string{"google", "organic", "live", "regular"}},
		// SERP — task_post collapses to "task".
		{"serp/google/organic/task_post", "serp", []string{"google", "organic", "task"}},
		// Labs prefix gets aliased.
		{"dataforseo_labs/google/keyword_overview/live", "labs", []string{"google", "keyword-overview", "live"}},
		// Path-param segments dropped.
		{"serp/google/organic/task_get/advanced/{id}", "serp", []string{"google", "organic", "task-get", "advanced"}},
		// Backlinks unchanged.
		{"backlinks/summary/live", "backlinks", []string{"summary", "live"}},
		// Leading /v3/ trimmed.
		{"/v3/on_page/instant_pages", "onpage", []string{"instant-pages"}},
		// Unknown top-level falls back gracefully.
		{"weird_thing/foo/bar", "weird-thing", []string{"foo", "bar"}},
	}
	for _, c := range cases {
		gotCat, gotSub := Categorize(c.path)
		if gotCat != c.wantCat {
			t.Errorf("Categorize(%q) cat = %q, want %q", c.path, gotCat, c.wantCat)
		}
		if !reflect.DeepEqual(gotSub, c.wantSub) {
			t.Errorf("Categorize(%q) sub = %v, want %v", c.path, gotSub, c.wantSub)
		}
	}
}

func TestIsTaskPost(t *testing.T) {
	yes := []string{
		"serp/google/organic/task_post",
		"/v3/serp/bing/organic/task_post",
	}
	no := []string{
		"serp/google/organic/live/regular",
		"serp/google/organic/task_get/regular/{id}",
		"",
	}
	for _, p := range yes {
		if !IsTaskPost(p) {
			t.Errorf("IsTaskPost(%q) = false, want true", p)
		}
	}
	for _, p := range no {
		if IsTaskPost(p) {
			t.Errorf("IsTaskPost(%q) = true, want false", p)
		}
	}
}

func TestFindTaskGetPathPrefersAdvanced(t *testing.T) {
	all := map[string]struct{}{
		"serp/google/organic/task_get/regular/{id}":  {},
		"serp/google/organic/task_get/advanced/{id}": {},
		"serp/google/organic/task_get/html/{id}":     {},
	}
	got := FindTaskGetPath("serp/google/organic/task_post", all)
	want := "serp/google/organic/task_get/advanced"
	if got != want {
		t.Errorf("FindTaskGetPath = %q, want %q", got, want)
	}
}

func TestFindTaskGetPathFallsBack(t *testing.T) {
	// No advanced/regular/html — picks any matching task_get path.
	all := map[string]struct{}{
		"serp/bing/organic/task_get/desktop/{id}": {},
	}
	got := FindTaskGetPath("serp/bing/organic/task_post", all)
	want := "serp/bing/organic/task_get/desktop"
	if got != want {
		t.Errorf("FindTaskGetPath = %q, want %q", got, want)
	}
}

func TestFindTaskGetPathNoMatch(t *testing.T) {
	got := FindTaskGetPath("serp/google/organic/task_post", map[string]struct{}{})
	if got != "" {
		t.Errorf("FindTaskGetPath = %q, want empty", got)
	}
}

func TestFindTaskGetPathLiveReturnsEmpty(t *testing.T) {
	if FindTaskGetPath("serp/google/organic/live/regular", nil) != "" {
		t.Error("expected empty for live-mode path")
	}
}
