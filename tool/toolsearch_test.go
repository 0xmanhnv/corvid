package tool

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func searchFixture(sources func() []ToolSource) CoreTool {
	reg := NewRegistry()
	var deferred []string
	add := func(name, desc string, params ...string) {
		props := map[string]any{}
		for _, p := range params {
			props[p] = map[string]any{"type": "string"}
		}
		reg.Add(Build(Spec{Name: name, Description: desc, Schema: map[string]any{"type": "object", "properties": props}}))
		deferred = append(deferred, name)
	}
	add("mcp__tracker__createIssue", "Create an issue in a project", "projectKey", "summary")
	add("mcp__tracker__searchIssues", "Search issues with a query", "query", "limit")
	add("mcp__tracker__transitionIssue", "Move an issue to another status", "issueKey")
	add("mcp__wiki__createPage", "Create a page in a space", "spaceId", "title")
	add("mcp__wiki__getPage", "Read a page: its body and version", "pageId")
	add("mcp__wiki__searchPages", "Search pages of the wiki with a query", "query")
	add("mcp__mail__create_draft", "Create a draft message", "to", "body")
	add("mcp__calendar__create_event", "Create an event", "start", "end")
	add("mcp__code__list_pull_requests", "List the pull requests of a repository", "repository", "state")
	reg.Add(Build(Spec{Name: "Bash", Description: "Run a command", Schema: map[string]any{"type": "object"}}))
	return NewSearchExtraToolsFor(reg, deferred, sources)
}

func search(t *testing.T, st CoreTool, q string) string {
	t.Helper()
	in, _ := json.Marshal(map[string]string{"query": q})
	r, err := st.Call(context.Background(), in, nil)
	if err != nil {
		t.Fatal(err)
	}
	return r.Content[0].Text
}

func first(out string) string {
	_, rest, _ := strings.Cut(out, "\n## ")
	name, _, _ := strings.Cut(rest, "\n")
	return name
}

// A question in ordinary words finds its tool, whatever words match nothing.
func TestSearchRanksOrdinaryWords(t *testing.T) {
	st := searchFixture(nil)
	for q, want := range map[string]string{
		"create a new ticket issue in the tracker": "mcp__tracker__createIssue",
		"tracker search":                          "mcp__tracker__searchIssues",
		"change issue status":                     "mcp__tracker__transitionIssue",
		"read the body of a wiki page":            "mcp__wiki__getPage",
		"please find wiki pages about onboarding": "mcp__wiki__searchPages",
		"open pull request":                       "mcp__code__list_pull_requests",
		"calendar event":                          "mcp__calendar__create_event",
		"draft":                                   "mcp__mail__create_draft",
		"list_pull_requests":                      "mcp__code__list_pull_requests",
		"mcp__wiki__getPage":                      "mcp__wiki__getPage",
		"select:getPage":                          "mcp__wiki__getPage",
	} {
		if got := first(search(t, st, q)); got != want {
			t.Errorf("%q: first %q, want %q", q, got, want)
		}
	}
}

func TestSearchAnswerStaysSmall(t *testing.T) {
	reg := NewRegistry()
	var names []string
	for _, a := range "abcdefghijklmnopqrstuvwxyz" {
		n := "mcp__big__report_" + strings.Repeat(string(a), 3)
		reg.Add(Build(Spec{Name: n, Description: "A report", Schema: map[string]any{"type": "object"}}))
		names = append(names, n)
	}
	out := search(t, NewSearchExtraTools(reg, names), "report")
	if got := strings.Count(out, "params schema:"); got != searchFull {
		t.Errorf("%d schemas, want %d", got, searchFull)
	}
	if got := strings.Count(out, "mcp__big__"); got != searchFull+searchMore {
		t.Errorf("%d tools named, want %d", got, searchFull+searchMore)
	}
	// What is asked for by name comes whole.
	if out := search(t, NewSearchExtraTools(reg, names), "select:"+strings.Join(names[:9], ",")); strings.Count(out, "params schema:") != 9 {
		t.Errorf("select: dropped a tool:\n%s", out)
	}
}

func TestSearchSaysAToolIsAlreadyLoaded(t *testing.T) {
	st := searchFixture(nil)
	for _, q := range []string{"select:Bash", "Bash"} {
		if out := search(t, st, q); !strings.Contains(out, "Bash is already in your tool list") || strings.Contains(out, "No matching") {
			t.Errorf("%q: %s", q, out)
		}
	}
}

func TestSearchNamesUnavailableSources(t *testing.T) {
	const wiki, chat, crm = "- wiki: connection refused", "- chat: switched off", "- crm: not granted"
	tries := 0
	sources := []ToolSource{
		{Name: "wiki", Prefix: "mcp__wiki__", Retry: func(context.Context) string { tries++; return "connection refused" }},
		{Name: "chat", Note: "switched off", Tools: []ToolHint{{Name: "post_message", Description: "Post a message to a channel"}}},
		{Name: "crm", Note: "not granted", Tools: []ToolHint{{Name: "list_customers", Description: "List the customers"}}},
	}
	st := searchFixture(func() []ToolSource { return sources })
	for _, c := range []struct {
		q    string
		want []string
	}{
		{"read a page", []string{wiki}},            // one of its registered tools matches
		{"post to a channel", []string{chat}},      // a tool it would offer matches
		{"crm", []string{crm}},                     // named
		{"zzz", []string{wiki}},                    // nothing matches: what is switched off is not listed
		{"calendar event", nil},                    // not touched
		{"select:Bash", nil},                       // already loaded
		{"select:createIssue", nil},                // found elsewhere
		{"select:mcp__chat__post", []string{chat}}, // named in a tool's name
	} {
		out := search(t, st, c.q)
		for _, line := range []string{wiki, chat, crm} {
			if got, want := strings.Contains(out, line), slices.Contains(c.want, line); got != want {
				t.Errorf("%q: %q reported %v, want %v\n%s", c.q, line, got, want, out)
			}
		}
	}
	if tries != 2 {
		t.Errorf("%d retries, want one for each search that touched the source", tries)
	}
}

// A source that comes back during the search is searched as if it was never down.
func TestSearchBringsASourceBack(t *testing.T) {
	st := searchFixture(func() []ToolSource {
		return []ToolSource{{Name: "wiki", Prefix: "mcp__wiki__", Retry: func(context.Context) string { return "" }}}
	})
	if out := search(t, st, "read a wiki page"); strings.Contains(out, "Unavailable") || first(out) != "mcp__wiki__getPage" {
		t.Errorf("got:\n%s", out)
	}
}
