package github

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// webBase is a variable so package tests can exercise HTML scraping without a network.
var webBase = "https://github.com"

// webRequestDelay spaces out public HTML requests politely; tests may set it to 0.
var webRequestDelay = 500 * time.Millisecond

const (
	webUserAgent    = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0 Safari/537.36"
	maxWebTabPages  = 3
	maxWebRedirects = 3
)

var (
	webPacerMu    sync.Mutex
	webLastFetch  time.Time
	reUserHref    = regexp.MustCompile(`^/([A-Za-z0-9][A-Za-z0-9-]*)/?$`)
	reTabHref     = regexp.MustCompile(`[?&]tab=(followers|following)(?:&|$)`)
	reCountNumber = regexp.MustCompile(`([\d,.]+\s*[kKmM]?)`)
	reHTMLAttr    = regexp.MustCompile(`([A-Za-z0-9_-]+)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'=<>` + "`" + `]+))`)
	reHTMLTag     = regexp.MustCompile(`<[^>]*>`)
)

// UserProfile holds public GitHub user metadata used to evaluate popularity.
type UserProfile struct {
	Login     string `json:"login"`
	Type      string `json:"type"`
	Followers int    `json:"followers"`
	Following int    `json:"following"`
}

// GetUserProfile scrapes a public GitHub profile HTML page to read followers/following counts.
func GetUserProfile(ctx context.Context, client *Client, login string) (UserProfile, error) {
	login = strings.TrimSpace(login)
	if !validSegment(login) {
		return UserProfile{}, errors.New("invalid GitHub username")
	}
	body, err := fetchPublicHTML(ctx, client, "/"+url.PathEscape(login))
	if err != nil {
		return UserProfile{}, err
	}
	parsed := parseProfileHTML(body)
	if !parsed.hasFollowers && !parsed.hasFollowing {
		return UserProfile{}, errors.New("could not parse GitHub profile counts")
	}
	return UserProfile{
		Login:     login,
		Type:      "User",
		Followers: parsed.followers,
		Following: parsed.following,
	}, nil
}

// ListUserFriends scrapes public ?tab=followers and ?tab=following HTML pages,
// deduplicated case-insensitively and excluding the user themselves.
func ListUserFriends(ctx context.Context, client *Client, login string, includeFollowers, includeFollowing bool) ([]string, error) {
	login = strings.TrimSpace(login)
	if !validSegment(login) {
		return nil, errors.New("invalid GitHub username")
	}
	seen := map[string]bool{strings.ToLower(login): true}
	friends := []string{}
	fetchTab := func(tab string) error {
		for page := 1; page <= maxWebTabPages; page++ {
			var relPath string
			if page == 1 {
				relPath = fmt.Sprintf("/%s?tab=%s", url.PathEscape(login), tab)
			} else {
				relPath = fmt.Sprintf("/%s?page=%d&tab=%s", url.PathEscape(login), page, tab)
			}
			body, err := fetchPublicHTML(ctx, client, relPath)
			if err != nil {
				return err
			}
			parsed := parseProfileHTML(body)
			for _, u := range parsed.users {
				if !validSegment(u) {
					continue
				}
				key := strings.ToLower(u)
				if seen[key] {
					continue
				}
				seen[key] = true
				friends = append(friends, u)
			}
			if len(parsed.users) == 0 || !parsed.hasNext {
				break
			}
		}
		return nil
	}
	if includeFollowers {
		if err := fetchTab("followers"); err != nil {
			return nil, err
		}
	}
	if includeFollowing {
		if err := fetchTab("following"); err != nil {
			return nil, err
		}
	}
	return friends, nil
}

func waitWebPacer(ctx context.Context) error {
	if webRequestDelay <= 0 {
		return ctx.Err()
	}
	webPacerMu.Lock()
	wait := webRequestDelay - time.Since(webLastFetch)
	if wait < 0 {
		wait = 0
	}
	webLastFetch = time.Now().Add(wait)
	webPacerMu.Unlock()
	if wait <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func fetchPublicHTML(ctx context.Context, client *Client, relPath string) (string, error) {
	if err := waitWebPacer(ctx); err != nil {
		return "", err
	}
	base, err := url.Parse(webBase)
	if err != nil || base.Scheme == "" || base.Host == "" || base.User != nil {
		return "", errors.New("invalid GitHub web base")
	}
	rel, err := url.Parse(relPath)
	if err != nil || rel.IsAbs() || rel.Host != "" || rel.User != nil || !strings.HasPrefix(rel.Path, "/") || strings.HasPrefix(relPath, "//") {
		return "", errors.New("invalid GitHub web path")
	}
	target := base.ResolveReference(rel)

	httpClient := &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxWebRedirects {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != base.Scheme || !strings.EqualFold(req.URL.Host, base.Host) || req.URL.User != nil {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}
	if client != nil && client.http != nil && client.http.Transport != nil {
		httpClient.Transport = client.http.Transport
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return "", errors.New("cannot construct GitHub web request")
	}
	req.Header.Set("User-Agent", webUserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml")

	resp, err := httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", networkError(err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	closeErr := resp.Body.Close()
	if readErr != nil || closeErr != nil {
		return "", errors.New("cannot read GitHub web response")
	}
	if len(body) > maxBody {
		return "", errors.New("GitHub web response exceeds 2 MiB")
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden {
		return "", &HTTPStatusError{StatusCode: resp.StatusCode, RetryAfter: responseCooldown(resp.Header, time.Now())}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", &HTTPStatusError{StatusCode: resp.StatusCode}
	}
	text := string(body)
	if strings.Contains(text, "Sign in to GitHub") && !strings.Contains(text, "data-hovercard-type") {
		return "", errors.New("GitHub returned a sign-in page")
	}
	return text, nil
}

type parsedProfileHTML struct {
	users        []string
	hasNext      bool
	followers    int
	following    int
	hasFollowers bool
	hasFollowing bool
}

func parseProfileHTML(doc string) parsedProfileHTML {
	var out parsedProfileHTML
	lower := strings.ToLower(doc)
	pos := 0
	for pos < len(doc) {
		idx := strings.Index(lower[pos:], "<a")
		if idx < 0 {
			break
		}
		start := pos + idx
		after := start + 2
		if after >= len(doc) || !isTagBoundary(doc[after]) {
			pos = after
			continue
		}
		openEnd := findTagClose(doc, after)
		if openEnd < 0 {
			break
		}
		attrStr := doc[after:openEnd]
		attrs := parseHTMLAttrs(attrStr)

		for _, r := range strings.Fields(strings.ToLower(attrs["rel"])) {
			if r == "next" {
				out.hasNext = true
			}
		}
		for _, c := range strings.Fields(strings.ToLower(attrs["class"])) {
			if c == "next_page" {
				out.hasNext = true
			}
		}

		// Find matching </a> handling nested anchors conservatively.
		bodyStart := openEnd + 1
		bodyEnd, nextPos := findAnchorEnd(lower, bodyStart)
		inner := ""
		if bodyEnd >= bodyStart {
			inner = strings.Join(strings.Fields(html.UnescapeString(reHTMLTag.ReplaceAllString(doc[bodyStart:bodyEnd], " "))), " ")
		}

		href := html.UnescapeString(attrs["href"])
		if attrs["data-hovercard-type"] == "user" {
			if m := reUserHref.FindStringSubmatch(href); len(m) == 2 {
				out.users = append(out.users, m[1])
			}
		}
		if m := reTabHref.FindStringSubmatch(href); len(m) == 2 {
			if num := reCountNumber.FindStringSubmatch(inner); len(num) == 2 {
				if val, ok := parseCompactCount(num[1]); ok {
					if m[1] == "followers" {
						out.followers = val
						out.hasFollowers = true
					} else {
						out.following = val
						out.hasFollowing = true
					}
				}
			}
		}

		pos = nextPos
	}
	return out
}

func isTagBoundary(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '>' || b == '/'
}

func findTagClose(s string, from int) int {
	var quote byte
	for i := from; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
		} else if c == '>' {
			return i
		}
	}
	return -1
}

func findAnchorEnd(lower string, from int) (int, int) {
	depth := 1
	i := from
	for i < len(lower) {
		nextOpen := strings.Index(lower[i:], "<a")
		nextClose := strings.Index(lower[i:], "</a")
		if nextClose < 0 {
			return len(lower), len(lower)
		}
		if nextOpen >= 0 && nextOpen < nextClose {
			pos := i + nextOpen + 2
			if pos < len(lower) && isTagBoundary(lower[pos]) {
				end := findTagClose(lower, pos)
				if end < 0 {
					return len(lower), len(lower)
				}
				depth++
				i = end + 1
				continue
			}
			i = pos
			continue
		}
		closeStart := i + nextClose
		afterClose := closeStart + 3
		if afterClose < len(lower) && isTagBoundary(lower[afterClose]) {
			end := findTagClose(lower, afterClose)
			if end < 0 {
				return closeStart, len(lower)
			}
			depth--
			if depth == 0 {
				return closeStart, end + 1
			}
			i = end + 1
			continue
		}
		i = afterClose
	}
	return len(lower), len(lower)
}

func parseHTMLAttrs(s string) map[string]string {
	matches := reHTMLAttr.FindAllStringSubmatch(s, -1)
	attrs := make(map[string]string, len(matches))
	for _, m := range matches {
		name := strings.ToLower(m[1])
		val := m[2]
		if val == "" {
			val = m[3]
		}
		if val == "" {
			val = m[4]
		}
		attrs[name] = html.UnescapeString(val)
	}
	return attrs
}

func parseCompactCount(raw string) (int, bool) {
	s := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(raw), ",", ""), " ", ""))
	if s == "" {
		return 0, false
	}
	multiplier := 1.0
	if strings.HasSuffix(s, "k") {
		multiplier = 1000
		s = strings.TrimSuffix(s, "k")
	} else if strings.HasSuffix(s, "m") {
		multiplier = 1_000_000
		s = strings.TrimSuffix(s, "m")
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, false
	}
	return int(math.Round(v * multiplier)), true
}
