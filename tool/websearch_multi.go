package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html"
)

// ─── All sources at once ─────────────────────────────────────────────────────
// Backend "all" asks every source that is usable with the given config in
// parallel and merges the answers. One source that is slow, down or rate-limited
// costs its own results only.

const (
	// multiSourceTimeout bounds one source, so a slow one can't hold back the rest.
	multiSourceTimeout = 12 * time.Second
	// multiSourceRest is how long a source is left alone after it said "too many
	// requests" without saying for how long; multiMaxRest caps what it may ask for.
	multiSourceRest = 5 * time.Minute
	multiMaxRest    = 24 * time.Hour
	multiLimit      = 8
	// specialistWeight ranks the best hit of a source that covers one site only
	// just below the fourth hit of a web engine: seen, but not in front.
	specialistWeight = 0.94
	// specialistLimit is how many hits such a source may give, so it can't fill
	// the list when the web engines are down.
	specialistLimit = 3
	rankConstant    = 60
)

// rateLimitError is a source's "too many requests"; retryAfter is 0 when it did
// not say how long to wait.
type rateLimitError struct {
	msg        string
	retryAfter time.Duration
}

func (e *rateLimitError) Error() string { return e.msg }

type multiSource struct {
	searchProvider
	weight float64

	mu    sync.Mutex
	until time.Time // resting until then
}

type multiProvider struct {
	sources []*multiSource
	now     func() time.Time
}

func newMultiProvider(cfg WebSearchConfig, client *http.Client) (*multiProvider, error) {
	m := &multiProvider{now: time.Now}
	add := func(w float64, p searchProvider) {
		m.sources = append(m.sources, &multiSource{searchProvider: p, weight: w})
	}
	add(1, &ddgsProvider{client: client, endpoint: ddgsEndpoint})
	if k := strings.TrimSpace(cfg.BraveAPIKey); k != "" {
		add(1, &braveProvider{apiKey: k, client: client, endpoint: braveEndpoint})
	}
	if k := strings.TrimSpace(cfg.TavilyAPIKey); k != "" {
		add(1, &tavilyProvider{apiKey: k, client: client, endpoint: tavilyEndpoint})
	}
	if strings.TrimSpace(cfg.SearXNGURL) != "" {
		p, err := newSearXNG(cfg)
		if err != nil {
			return nil, err
		}
		add(1, p)
	}
	add(specialistWeight, &stackExchangeProvider{site: "stackoverflow", host: "stackoverflow.com", client: client, endpoint: stackExchangeEndpoint})
	add(specialistWeight, &stackExchangeProvider{site: "security", host: "security.stackexchange.com", client: client, endpoint: stackExchangeEndpoint})
	add(specialistWeight, &githubProvider{token: strings.TrimSpace(cfg.GitHubToken), client: client, endpoint: githubSearchEndpoint})
	return m, nil
}

func (m *multiProvider) Name() string { return "all" }

// Timeout is the cap of the whole search: every source runs at once.
func (m *multiProvider) Timeout() time.Duration { return multiSourceTimeout + 3*time.Second }

func (m *multiProvider) Search(ctx context.Context, query string, limit int) ([]SearchResult, error) {
	out, failed := m.searchAll(ctx, query, limit)
	if len(out) == 0 && len(failed) == len(m.sources) {
		return nil, errors.New("no source answered: " + failureText(failed))
	}
	return out, nil
}

// searchAll returns the merged results and, per source that gave none because
// it failed, the reason.
func (m *multiProvider) searchAll(ctx context.Context, query string, limit int) ([]SearchResult, map[string]string) {
	type answer struct {
		hits []SearchResult
		err  error
	}
	answers := make([]answer, len(m.sources))
	var wg sync.WaitGroup
	for i, s := range m.sources {
		wg.Add(1)
		go func() {
			defer wg.Done()
			answers[i].hits, answers[i].err = s.ask(ctx, query, limit, m.now)
		}()
	}
	wg.Wait()

	type merged struct {
		SearchResult
		score float64
	}
	byURL := map[string]*merged{}
	var order []*merged
	failed := map[string]string{}
	for i, a := range answers {
		s := m.sources[i]
		if a.err != nil {
			failed[s.Name()] = a.err.Error()
			continue
		}
		seen := map[string]bool{} // a source counts once per page
		for pos, h := range a.hits {
			key := resultKey(h.URL)
			if key == "" || seen[key] {
				continue
			}
			seen[key] = true
			r := byURL[key]
			if r == nil {
				r = &merged{SearchResult: h}
				byURL[key] = r
				order = append(order, r)
			} else if len(h.Description) > len(r.Description) {
				r.Description = h.Description
			}
			r.score += s.weight / float64(rankConstant+pos+1)
			r.Sources = append(r.Sources, s.Name())
		}
	}
	sort.SliceStable(order, func(i, j int) bool { return order[i].score > order[j].score })
	if len(order) > limit {
		order = order[:limit]
	}
	out := make([]SearchResult, len(order))
	for i, r := range order {
		r.Position = i + 1
		out[i] = r.SearchResult
	}
	return out, failed
}

func (s *multiSource) ask(ctx context.Context, query string, limit int, now func() time.Time) ([]SearchResult, error) {
	s.mu.Lock()
	until := s.until
	s.mu.Unlock()
	if wait := until.Sub(now()); wait > 0 {
		return nil, fmt.Errorf("rate-limited, asked again in %s", wait.Round(time.Second))
	}
	ctx, cancel := context.WithTimeout(ctx, multiSourceTimeout)
	defer cancel()
	if s.weight < 1 {
		limit = min(limit, specialistLimit)
	}
	hits, err := s.Search(ctx, query, limit)
	if err == nil && len(hits) == 0 && s.weight < 1 {
		// These APIs want every word on the page: ask once more with fewer.
		if short := keyWords(query, 3); short != "" {
			hits, err = s.Search(ctx, short, limit)
		}
	}
	var rl *rateLimitError
	if errors.As(err, &rl) {
		rest := rl.retryAfter
		if rest <= 0 {
			rest = multiSourceRest
		}
		s.mu.Lock()
		s.until = now().Add(min(rest, multiMaxRest))
		s.mu.Unlock()
	}
	return hits, err
}

// keyWords keeps the n longest words of query, in their order: the longest are
// usually the telling ones. "" when query has no more than n words.
func keyWords(query string, n int) string {
	words := strings.Fields(query)
	if len(words) <= n {
		return ""
	}
	byLen := make([]int, len(words))
	for i := range byLen {
		byLen[i] = i
	}
	sort.SliceStable(byLen, func(a, b int) bool { return len(words[byLen[a]]) > len(words[byLen[b]]) })
	keep := byLen[:n]
	sort.Ints(keep)
	out := make([]string, n)
	for i, k := range keep {
		out[i] = words[k]
	}
	return strings.Join(out, " ")
}

func failureText(failed map[string]string) string {
	names := make([]string, 0, len(failed))
	for n := range failed {
		names = append(names, n)
	}
	sort.Strings(names)
	for i, n := range names {
		names[i] = n + ": " + failed[n]
	}
	return strings.Join(names, "; ")
}

// resultKey is what two sources' links to one page have in common: no scheme,
// "www.", fragment, trailing slash or tracking parameter. "" = not a web page.
func resultKey(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	q := u.Query()
	for k := range q {
		if l := strings.ToLower(k); strings.HasPrefix(l, "utm_") || l == "gclid" || l == "fbclid" {
			q.Del(k)
		}
	}
	key := strings.TrimPrefix(strings.ToLower(u.Host), "www.") + strings.TrimSuffix(u.EscapedPath(), "/")
	if len(q) > 0 {
		key += "?" + q.Encode()
	}
	return key
}

// getJSON reads one JSON answer of a search API.
func getJSON(client *http.Client, req *http.Request, name string, v any) error {
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "corvid-websearch")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFetchBytes))
	if err != nil {
		return err
	}
	limited := resp.StatusCode == http.StatusTooManyRequests ||
		(resp.StatusCode == http.StatusBadRequest && strings.Contains(string(body), "throttle_violation")) || // Stack Exchange
		(resp.StatusCode == http.StatusForbidden && (resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != ""))
	if limited {
		e := &rateLimitError{msg: fmt.Sprintf("%s is rate-limiting (HTTP %d)", name, resp.StatusCode)}
		if d, err := time.ParseDuration(resp.Header.Get("Retry-After") + "s"); err == nil {
			e.retryAfter = d
		} else if n, err := json.Number(resp.Header.Get("X-RateLimit-Reset")).Int64(); err == nil {
			e.retryAfter = time.Until(time.Unix(n, 0))
		}
		return e
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s returned HTTP %d", name, resp.StatusCode)
	}
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("could not parse the %s response: %w", name, err)
	}
	return nil
}

// plainText drops the markup some APIs put in titles and excerpts.
func plainText(s string) string {
	z := html.NewTokenizer(strings.NewReader(s))
	var b strings.Builder
	for {
		switch z.Next() {
		case html.ErrorToken:
			return strings.Join(strings.Fields(b.String()), " ")
		case html.TextToken:
			b.Write(z.Text())
		}
	}
}

func clipText(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// ─── SearXNG ─────────────────────────────────────────────────────────────────
// A self-hosted metasearch engine. Its JSON output has to be allowed in its
// settings.yml (search.formats).

type searxngProvider struct {
	client   *http.Client
	endpoint string
}

func newSearXNG(cfg WebSearchConfig) (*searxngProvider, error) {
	u, err := url.Parse(strings.TrimSpace(cfg.SearXNGURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("web_search: the SearXNG address must be an http(s) URL")
	}
	u.RawQuery, u.Fragment = "", ""
	client := newFetchClient(WebFetchConfig{CACert: cfg.CACert, InsecureTLS: cfg.InsecureTLS})
	client.CheckRedirect = credentialRedirect
	return &searxngProvider{client: client, endpoint: strings.TrimSuffix(strings.TrimSuffix(u.String(), "/"), "/search") + "/search"}, nil
}

func (p *searxngProvider) Name() string { return "searxng" }

func (p *searxngProvider) Search(ctx context.Context, query string, limit int) ([]SearchResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.endpoint+"?"+url.Values{"q": {query}, "format": {"json"}}.Encode(), nil)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Results []struct{ Title, URL, Content string }
	}
	if err := getJSON(p.client, req, "SearXNG", &payload); err != nil {
		if strings.HasSuffix(err.Error(), "HTTP 403") {
			return nil, errors.New("SearXNG returned HTTP 403: allow the json format in its settings.yml (search.formats)")
		}
		return nil, err
	}
	var out []SearchResult
	for _, r := range payload.Results {
		if len(out) >= limit {
			break
		}
		out = append(out, SearchResult{Title: r.Title, URL: r.URL, Description: r.Content, Position: len(out) + 1})
	}
	return out, nil
}

// ─── Stack Exchange ──────────────────────────────────────────────────────────
// Official API, no key: about 300 requests a day per address.

const stackExchangeEndpoint = "https://api.stackexchange.com/2.3/search/excerpts"

type stackExchangeProvider struct {
	site, host string
	client     *http.Client
	endpoint   string
}

func (p *stackExchangeProvider) Name() string { return p.host }

func (p *stackExchangeProvider) Search(ctx context.Context, query string, limit int) ([]SearchResult, error) {
	q := url.Values{"q": {query}, "site": {p.site}, "sort": {"relevance"}, "order": {"desc"}, "pagesize": {fmt.Sprint(limit)}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.endpoint+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Items []struct {
			Title      string `json:"title"`
			Excerpt    string `json:"excerpt"`
			ItemType   string `json:"item_type"`
			QuestionID int64  `json:"question_id"`
			AnswerID   int64  `json:"answer_id"`
		} `json:"items"`
	}
	if err := getJSON(p.client, req, p.host, &payload); err != nil {
		return nil, err
	}
	var out []SearchResult
	seen := map[int64]bool{} // one hit per question
	for _, it := range payload.Items {
		if len(out) >= limit || seen[it.QuestionID] {
			continue
		}
		seen[it.QuestionID] = true
		link := fmt.Sprintf("https://%s/q/%d", p.host, it.QuestionID)
		if it.ItemType == "answer" && it.AnswerID > 0 {
			link = fmt.Sprintf("https://%s/a/%d", p.host, it.AnswerID)
		}
		out = append(out, SearchResult{Title: plainText(it.Title), URL: link, Description: plainText(it.Excerpt), Position: len(out) + 1})
	}
	return out, nil
}

// ─── GitHub ──────────────────────────────────────────────────────────────────
// Repositories only (issues of unrelated projects drown everything else).
// Official search API: 10 requests a minute without a token, 30 with one.

const githubSearchEndpoint = "https://api.github.com/search/repositories"

type githubProvider struct {
	token    string
	client   *http.Client
	endpoint string
}

func (p *githubProvider) Name() string { return "github" }

func (p *githubProvider) Search(ctx context.Context, query string, limit int) ([]SearchResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.endpoint+"?"+url.Values{"q": {query}, "per_page": {fmt.Sprint(limit)}}.Encode(), nil)
	if err != nil {
		return nil, err
	}
	if p.token != "" {
		req.Header.Set("Authorization", "Bearer "+p.token)
	}
	var payload struct {
		Items []struct {
			FullName    string `json:"full_name"`
			URL         string `json:"html_url"`
			Description string `json:"description"`
		} `json:"items"`
	}
	if err := getJSON(p.client, req, "GitHub", &payload); err != nil {
		return nil, err
	}
	var out []SearchResult
	for _, it := range payload.Items {
		if len(out) >= limit {
			break
		}
		out = append(out, SearchResult{
			Title: it.FullName, URL: it.URL,
			Description: clipText(strings.Join(strings.Fields(it.Description), " "), 300), Position: len(out) + 1,
		})
	}
	return out, nil
}
