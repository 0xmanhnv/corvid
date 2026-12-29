package tool

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type fakeSource struct {
	name  string
	hits  []SearchResult
	err   error
	calls int
}

func (f *fakeSource) Name() string { return f.name }
func (f *fakeSource) Search(context.Context, string, int) ([]SearchResult, error) {
	f.calls++
	return f.hits, f.err
}

func hitsOf(urls ...string) (out []SearchResult) {
	for _, u := range urls {
		out = append(out, SearchResult{Title: u, URL: u})
	}
	return out
}

func multiOf(ps ...searchProvider) *multiProvider {
	m := &multiProvider{now: time.Now}
	for _, p := range ps {
		m.sources = append(m.sources, &multiSource{searchProvider: p, weight: 1})
	}
	return m
}

func TestMultiMergesOnePagePerURL(t *testing.T) {
	m := multiOf(
		&fakeSource{name: "a", hits: hitsOf("https://x.example/1", "https://www.x.example/2/?utm_source=q#top")},
		&fakeSource{name: "b", hits: hitsOf("http://x.example/2", "https://x.example/3", "javascript:alert(1)")},
	)
	got, failed := m.searchAll(context.Background(), "q", 10)
	if len(failed) != 0 || len(got) != 3 {
		t.Fatalf("got %d results %+v, failed %v; want 3 pages", len(got), got, failed)
	}
	if resultKey(got[0].URL) != "x.example/2" || strings.Join(got[0].Sources, ",") != "a,b" || got[0].Position != 1 {
		t.Errorf("the page two sources agree on must come first with both named: %+v", got[0])
	}
}

func TestMultiOneSourceDownKeepsTheRest(t *testing.T) {
	down := &fakeSource{name: "down", err: &rateLimitError{msg: "too many"}}
	m := multiOf(down, &fakeSource{name: "up", hits: hitsOf("https://x.example/1")})
	now := time.Now()
	m.now = func() time.Time { return now }
	res, err := webSearchRunner(m)(context.Background(), json.RawMessage(`{"query":"q"}`), nil)
	if err != nil || res.IsError {
		t.Fatalf("one source down failed the search: %v %+v", err, res)
	}
	got, failed := m.searchAll(context.Background(), "q", 5)
	if len(got) != 1 || failed["down"] == "" || down.calls != 1 {
		t.Errorf("results %v, failed %v, calls %d; a rate-limited source must rest", got, failed, down.calls)
	}
	now = now.Add(multiSourceRest + time.Second)
	m.searchAll(context.Background(), "q", 5)
	if down.calls != 2 {
		t.Errorf("a rested source must be asked again, calls %d", down.calls)
	}
}

func TestMultiAllDownIsAnError(t *testing.T) {
	m := multiOf(&fakeSource{name: "a", err: errors.New("boom")})
	res, _ := webSearchRunner(m)(context.Background(), json.RawMessage(`{"query":"q"}`), nil)
	if !res.IsError {
		t.Error("no source answered, yet the search reports success")
	}
	if _, err := m.Search(context.Background(), "q", 3); err == nil || !strings.Contains(err.Error(), "a: boom") {
		t.Errorf("err = %v", err)
	}
	empty := multiOf(&fakeSource{name: "a"})
	if res, _ := webSearchRunner(empty)(context.Background(), json.RawMessage(`{"query":"q"}`), nil); res.IsError {
		t.Error("nothing found is an answer, not an error")
	}
}

func TestMultiPicksUsableSources(t *testing.T) {
	names := func(cfg WebSearchConfig) string {
		p, err := newSearchProvider(cfg)
		if err != nil {
			t.Fatal(err)
		}
		var n []string
		for _, s := range p.(*multiProvider).sources {
			n = append(n, s.Name())
		}
		return strings.Join(n, ",")
	}
	if got := names(WebSearchConfig{Backend: "all"}); got != "ddgs,stackoverflow.com,security.stackexchange.com,github" {
		t.Errorf("without keys: %s", got)
	}
	got := names(WebSearchConfig{Backend: "all", BraveAPIKey: "k", TavilyAPIKey: "k", SearXNGURL: "http://s.example:8080", DeepSeekAPIKey: "k"})
	if !strings.HasPrefix(got, "ddgs,brave-free,tavily,searxng,") || strings.Contains(got, "deepseek") {
		t.Errorf("with keys: %s", got)
	}
	if _, err := newSearchProvider(WebSearchConfig{Backend: "searxng", SearXNGURL: "file:///etc/passwd"}); err == nil {
		t.Error("a SearXNG address that is not http(s) was accepted")
	}
}

func TestSpecialistSourcesParse(t *testing.T) {
	var auth, q string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, q = r.Header.Get("Authorization"), r.URL.Query().Get("q")
		switch r.URL.Path {
		case "/se":
			_, _ = w.Write([]byte(`{"items":[{"title":"A &amp; B","excerpt":"use <span class=\"highlight\">this</span>","item_type":"answer","question_id":1,"answer_id":9},{"title":"A","question_id":1,"item_type":"question"}]}`))
		case "/gh":
			_, _ = w.Write([]byte(`{"items":[{"full_name":"o/r","html_url":"https://github.com/o/r","description":"line one  line two"}]}`))
		case "/sx/search":
			_, _ = w.Write([]byte(`{"results":[{"title":"T","url":"https://x.example","content":"C"}]}`))
		case "/limited":
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(403)
		}
	}))
	defer srv.Close()
	ctx := context.Background()

	se, err := (&stackExchangeProvider{site: "s", host: "h.example", client: srv.Client(), endpoint: srv.URL + "/se"}).Search(ctx, "q", 5)
	if err != nil || len(se) != 1 || se[0].URL != "https://h.example/a/9" || se[0].Title != "A & B" || se[0].Description != "use this" {
		t.Errorf("stack exchange: %+v %v", se, err)
	}
	gh, err := (&githubProvider{token: "tok", client: srv.Client(), endpoint: srv.URL + "/gh"}).Search(ctx, "boom", 5)
	if err != nil || len(gh) != 1 || gh[0].Description != "line one line two" || auth != "Bearer tok" || q != "boom" {
		t.Errorf("github: %+v %v auth=%q q=%q", gh, err, auth, q)
	}
	p, err := newSearXNG(WebSearchConfig{SearXNGURL: srv.URL + "/sx/", Proxy: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	if sx, err := p.Search(ctx, "q", 5); err != nil || len(sx) != 1 || sx[0].Description != "C" {
		t.Errorf("searxng: %+v %v", sx, err)
	}
	_, err = (&githubProvider{client: srv.Client(), endpoint: srv.URL + "/limited"}).Search(ctx, "q", 5)
	var rl *rateLimitError
	if !errors.As(err, &rl) || rl.retryAfter != 7*time.Second {
		t.Errorf("rate limit: %v", err)
	}
}

func TestSpecialistCannotFillTheList(t *testing.T) {
	m := multiOf(&fakeSource{name: "web", err: errors.New("down")})
	m.sources = append(m.sources, &multiSource{weight: specialistWeight, searchProvider: limitSource{}})
	if got, _ := m.searchAll(context.Background(), "q", 8); len(got) != specialistLimit {
		t.Errorf("a one-site source gave %d hits, want %d", len(got), specialistLimit)
	}
}

type limitSource struct{}

func (limitSource) Name() string { return "one-site" }
func (limitSource) Search(_ context.Context, _ string, limit int) (out []SearchResult, _ error) {
	for i := range limit {
		out = append(out, SearchResult{URL: "https://x.example/" + strings.Repeat("a", i+1)})
	}
	return out, nil
}

func TestKeyWords(t *testing.T) {
	if got := keyWords("Spring Boot actuator heapdump exposed", 3); got != "actuator heapdump exposed" {
		t.Errorf("got %q", got)
	}
	if got := keyWords("actuator heapdump", 3); got != "" {
		t.Errorf("a short query has nothing to drop, got %q", got)
	}
}
