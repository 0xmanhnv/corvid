package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"unicode"
)

// ToolSource is an outside source of tools that cannot serve them right now: an
// MCP server that is down, signed out or switched off. A search that touches it
// says so, so the model does not take a failed connection for a missing tool.
type ToolSource struct {
	// Name is what a query may call the source, e.g. "github".
	Name string
	// Prefix starts the names of its registered tools, e.g. "mcp__github__".
	// Empty when none are registered.
	Prefix string
	// Tools are tools it would offer that are not registered. They are only
	// matched against the query; the answer names the source, never them.
	Tools []ToolHint
	// Note says why it is unavailable and what can be done about it.
	Note string
	// Retry, when set, tries to bring the source back before the search
	// answers, and returns the new note, or "" when its tools work again. The
	// sources a search touches are retried at the same time; the host bounds
	// how long and how often.
	Retry func(ctx context.Context) string
}

// ToolHint is what is known of a tool that is not registered.
type ToolHint struct{ Name, Description string }

const (
	// searchFull is how many keyword matches come with their schema, and
	// searchMore how many further ones are named after them.
	searchFull = 5
	searchMore = 10
	// searchFloor drops matches that score below this share of the best one.
	searchFloor = 0.3
)

type toolSearch struct {
	reg      *Registry
	deferred map[string]bool
	ordered  []string // the deferred names, sorted
	sources  func() []ToolSource
}

// answer is the text a query gets.
func (x *toolSearch) answer(ctx context.Context, q string) string {
	var sources []ToolSource
	if x.sources != nil {
		sources = x.sources()
	}
	hinted := map[int]bool{}
	var full, more []CoreTool
	var direct []string
	if names, ok := strings.CutPrefix(q, "select:"); ok {
		full, direct = x.byName(strings.Split(names, ","))
	} else if full, direct = x.exact(q); len(full)+len(direct) == 0 {
		full, hinted = x.ranked(q, sources)
		if len(full) > searchFull {
			full, more = full[:searchFull], full[searchFull:]
			more = more[:min(len(more), searchMore)]
		}
	}
	// Before the schemas are read: a source that comes back may bring newer ones.
	down := x.unavailable(ctx, q, sources, hinted, append(append([]CoreTool(nil), full...), more...), len(direct) > 0)
	var b strings.Builder
	if len(full) > 0 {
		fmt.Fprintf(&b, "Found %d deferred tool(s). Invoke with %s({\"tool_name\":\"<name>\",\"params\":{...}}):\n",
			len(full)+len(more), ExecuteExtraToolName)
		for _, t := range full {
			schemaJSON, _ := json.Marshal(t.InputSchema())
			fmt.Fprintf(&b, "\n## %s\n%s\nparams schema: %s\n", t.Name(), t.Description(), schemaJSON)
		}
	}
	if len(more) > 0 {
		names := make([]string, len(more))
		for i, t := range more {
			names[i] = t.Name()
		}
		fmt.Fprintf(&b, "\nWeaker matches, load one with \"select:<name>\": %s\n", strings.Join(names, ", "))
	}
	for _, n := range direct {
		fmt.Fprintf(&b, "%s is already in your tool list: call it directly.\n", n)
	}
	if b.Len() == 0 {
		b.WriteString("No matching deferred tools for query: " + q + "\n")
	}
	b.WriteString(down)
	return strings.TrimRight(b.String(), "\n")
}

// byName resolves select: names. Each is a full name, or the end or a part of
// one, so "list_projects" also finds "mcp__tracker__list_projects".
func (x *toolSearch) byName(names []string) (found []CoreTool, direct []string) {
	seen := map[string]bool{}
	add := func(name string) {
		if t, ok := x.reg.Get(name); ok && !seen[name] {
			seen[name] = true
			found = append(found, t)
		}
	}
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		if x.deferred[n] {
			add(n)
			continue
		}
		if _, ok := x.reg.Get(n); ok {
			direct = append(direct, n)
			continue
		}
		lower := strings.ToLower(n)
		var ends, holds []string
		for _, name := range x.ordered {
			switch l := strings.ToLower(name); {
			case l == lower || strings.HasSuffix(l, "__"+lower):
				ends = append(ends, name)
			case strings.Contains(l, lower):
				holds = append(holds, name)
			}
		}
		for _, name := range append(ends, holds...) {
			add(name)
		}
	}
	return found, direct
}

// exact answers a keyword query that is just a tool's name.
func (x *toolSearch) exact(q string) (found []CoreTool, direct []string) {
	if strings.ContainsFunc(q, unicode.IsSpace) {
		return nil, nil
	}
	if t, ok := x.reg.Get(q); ok {
		if x.deferred[q] {
			return []CoreTool{t}, nil
		}
		return nil, []string{q}
	}
	return nil, nil
}

// ranked returns the deferred tools that match any word of q, best first, and
// the sources (by index) with an unregistered tool among the best matches. A
// word counts more the fewer tools have it, and more in a name than in a
// description, so "create jira issue" is not won by every tool that creates.
func (x *toolSearch) ranked(q string, sources []ToolSource) ([]CoreTool, map[int]bool) {
	hinted := map[int]bool{}
	words := searchWords(q)
	if len(words) == 0 {
		return nil, hinted
	}
	type doc struct {
		tool               CoreTool // nil for a source's hint
		source             int
		name, desc, params map[string]bool
	}
	var docs []doc
	for _, n := range x.ordered {
		t, ok := x.reg.Get(n)
		if !ok {
			continue
		}
		d := doc{tool: t, name: wordSet(n), desc: wordSet(t.Description()), params: map[string]bool{}}
		props, _ := t.InputSchema()["properties"].(map[string]any)
		for p := range props {
			for w := range wordSet(p) {
				d.params[w] = true
			}
		}
		docs = append(docs, d)
	}
	for i, s := range sources {
		for _, h := range s.Tools {
			docs = append(docs, doc{source: i, name: wordSet(s.Name + " " + h.Name), desc: wordSet(h.Description)})
		}
	}
	// weight is how strongly a document has a word: 0 when it does not.
	weight := func(d doc, w string) float64 {
		switch {
		case d.name[w]:
			return 3
		case d.desc[w]:
			return 1
		case hasPrefixWord(d.name, w), hasSameVerb(d.name, w):
			return 1.5
		case d.params[w], hasPrefixWord(d.desc, w):
			return 0.6
		}
		return 0
	}
	score := make([]float64, len(docs))
	for _, w := range words {
		n := 0
		ws := make([]float64, len(docs))
		for i, d := range docs {
			if ws[i] = weight(d, w); ws[i] > 0 {
				n++
			}
		}
		idf := math.Log(1 + (float64(len(docs)-n)+0.5)/(float64(n)+0.5))
		for i := range docs {
			score[i] += idf * ws[i]
		}
	}
	idx := make([]int, 0, len(docs))
	best := 0.0
	for i, s := range score {
		if s > 0 {
			idx = append(idx, i)
			best = max(best, s)
		}
	}
	sort.SliceStable(idx, func(a, b int) bool { return score[idx[a]] > score[idx[b]] })
	var out []CoreTool
	for pos, i := range idx {
		switch {
		case score[i] < searchFloor*best:
		case docs[i].tool != nil:
			out = append(out, docs[i].tool)
		case pos < searchFull:
			hinted[docs[i].source] = true
		}
	}
	return out, hinted
}

// unavailable names the sources that are down and that this search touched: the
// query names them or one of their tools matched. When nothing matched at all it
// is every source that is down, since any may have had it. It retries those
// that can be.
func (x *toolSearch) unavailable(ctx context.Context, q string, sources []ToolSource, hinted map[int]bool, matches []CoreTool, direct bool) string {
	words := wordSet(q)
	var hit []ToolSource
	for i, s := range sources {
		touched := hinted[i]
		for w := range wordSet(s.Name) {
			touched = touched || words[w]
		}
		for _, t := range matches {
			touched = touched || (s.Prefix != "" && strings.HasPrefix(t.Name(), s.Prefix))
		}
		if touched {
			hit = append(hit, s)
		}
	}
	if len(hit)+len(matches) == 0 && !direct {
		for _, s := range sources {
			if s.Retry != nil {
				hit = append(hit, s)
			}
		}
	}
	var wg sync.WaitGroup
	for i := range hit {
		if hit[i].Retry != nil {
			wg.Add(1)
			go func() {
				defer wg.Done()
				hit[i].Note = hit[i].Retry(ctx)
			}()
		}
	}
	wg.Wait()
	var b strings.Builder
	for _, s := range hit {
		if s.Note != "" {
			fmt.Fprintf(&b, "- %s: %s\n", s.Name, s.Note)
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return "\nUnavailable right now. This does not mean that the tool does not exist or that there is no data; do not report it as such:\n" + b.String()
}

// sameVerbs groups the verbs tools and people use for the same action.
var sameVerbs = [][]string{
	{"find", "search", "query", "lookup", "list"},
	{"get", "read", "fetch", "show", "view"},
	{"create", "add", "new", "make"},
	{"update", "edit", "change", "modify", "set"},
	{"delete", "remove"},
	{"send", "post", "publish"},
}

// hasSameVerb reports whether set has another verb for the action w names.
func hasSameVerb(set map[string]bool, w string) bool {
	for _, g := range sameVerbs {
		if slices.Contains(g, w) && slices.ContainsFunc(g, func(v string) bool { return set[v] }) {
			return true
		}
	}
	return false
}

// searchNoise are words that say nothing about which tool is meant.
var searchNoise = map[string]bool{"a": true, "an": true, "and": true, "by": true, "for": true, "from": true, "in": true, "is": true,
	"it": true, "mcp": true, "of": true, "on": true, "or": true, "that": true, "the": true, "this": true, "to": true, "tool": true, "use": true, "with": true}

// searchWords splits a text into its lower-case words, without noise and
// repeats: snake_case, kebab-case and camelCase names come apart, and a plural
// s goes.
func searchWords(s string) []string {
	var words []string
	seen := map[string]bool{}
	var cur []rune
	flush := func() {
		w := strings.ToLower(string(cur))
		cur = cur[:0]
		if len(w) > 3 && strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss") {
			w = w[:len(w)-1]
		}
		if w != "" && !searchNoise[w] && !seen[w] {
			seen[w] = true
			words = append(words, w)
		}
	}
	var prev rune
	for _, r := range s {
		switch {
		case !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r):
			flush()
		case unicode.IsUpper(r) && unicode.IsLower(prev):
			flush()
			cur = append(cur, r)
		default:
			cur = append(cur, r)
		}
		prev = r
	}
	flush()
	return words
}

func wordSet(s string) map[string]bool {
	set := map[string]bool{}
	for _, w := range searchWords(s) {
		set[w] = true
	}
	return set
}

// hasPrefixWord reports whether a word of set starts with w or w with it, for
// words long enough to mean something: "auth" and "authorization".
func hasPrefixWord(set map[string]bool, w string) bool {
	for h := range set {
		if min(len(h), len(w)) >= 4 && (strings.HasPrefix(h, w) || strings.HasPrefix(w, h)) {
			return true
		}
	}
	return false
}
