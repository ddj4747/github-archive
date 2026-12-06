package panel

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"githubarchive/internal/github"
	"githubarchive/internal/model"
)

const (
	defaultMaxConnections = 100
	defaultMaxDepth       = 1
	defaultMaxChecks      = 40

	minMaxConnections = 1
	maxMaxConnections = 10000
	minMaxDepth       = 1
	maxMaxDepth       = 3
	minMaxChecks      = 1
	maxMaxChecks      = 500

	friendSettingsFeed = "panel:friend_scan_settings"

	// friendLookupTimeout bounds how long interactive friend checks wait on GitHub HTML fetches.
	friendLookupTimeout = 30 * time.Second
)

var (
	fetchGitHubUserProfile  = github.GetUserProfile
	fetchGitHubUserFriends  = github.ListUserFriends
	friendCheckInitialDelay = 5 * time.Minute
	friendCheckTickInterval = time.Hour
	friendCheckPeriod       = 24 * time.Hour
	friendNow               = time.Now
)

type friendScanSettings struct {
	MaxConnections int `json:"max_connections"`
	MaxDepth       int `json:"max_depth"`
	MaxChecks      int `json:"max_checks"`
}

func defaultFriendScanSettings() friendScanSettings {
	return friendScanSettings{
		MaxConnections: defaultMaxConnections,
		MaxDepth:       defaultMaxDepth,
		MaxChecks:      defaultMaxChecks,
	}
}

func validateFriendScanSettings(s friendScanSettings) error {
	if s.MaxConnections < minMaxConnections || s.MaxConnections > maxMaxConnections {
		return errors.New("max_connections must be between 1 and 10000")
	}
	if s.MaxDepth < minMaxDepth || s.MaxDepth > maxMaxDepth {
		return errors.New("max_depth must be between 1 and 3")
	}
	if s.MaxChecks < minMaxChecks || s.MaxChecks > maxMaxChecks {
		return errors.New("max_checks must be between 1 and 500")
	}
	return nil
}

func (p *Server) friendSettings(ctx context.Context) friendScanSettings {
	def := defaultFriendScanSettings()
	var raw string
	err := p.db.QueryRowContext(ctx, `SELECT cursor FROM poll_cursors WHERE feed=?`, friendSettingsFeed).Scan(&raw)
	if err != nil || raw == "" {
		return def
	}
	var s friendScanSettings
	if err := json.Unmarshal([]byte(raw), &s); err != nil || validateFriendScanSettings(s) != nil {
		return def
	}
	return s
}

func (p *Server) saveFriendSettings(ctx context.Context, s friendScanSettings) error {
	if err := validateFriendScanSettings(s); err != nil {
		return err
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	_, err = p.db.ExecContext(ctx, `INSERT INTO poll_cursors(feed,cursor) VALUES(?,?) ON CONFLICT(feed) DO UPDATE SET cursor=excluded.cursor`, friendSettingsFeed, string(raw))
	return err
}

func (p *Server) friendSettingsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		jsonReply(w, p.friendSettings(r.Context()))
		return
	}
	if r.Method != http.MethodPut {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "application/json" && !strings.HasPrefix(ct, "application/json;") {
		http.Error(w, "JSON required", http.StatusUnsupportedMediaType)
		return
	}
	var s friendScanSettings
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		http.Error(w, "invalid settings", http.StatusBadRequest)
		return
	}
	var extra any
	if dec.Decode(&extra) != io.EOF {
		http.Error(w, "invalid settings", http.StatusBadRequest)
		return
	}
	if err := validateFriendScanSettings(s); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := p.saveFriendSettings(r.Context(), s); err != nil {
		http.Error(w, "cannot save settings", http.StatusInternalServerError)
		return
	}
	jsonReply(w, s)
}

func userDepth(u user) int {
	if u.AutoAddedDepth > 0 {
		return u.AutoAddedDepth
	}
	if u.AutoAdded {
		return 1
	}
	return 0
}

type addUserRequest struct {
	Login          string `json:"login"`
	PollInterval   string `json:"poll_interval"`
	Discover       bool   `json:"discover_repositories"`
	Authenticated  bool   `json:"authenticated_events"`
	AutoAddFriends bool   `json:"auto_add_friends"`
}

type addUserResponse struct {
	Login          string   `json:"login"`
	AddedFriends   []string `json:"added_friends"`
	SkippedPopular bool     `json:"skipped_popular,omitempty"`
	RateLimited    bool     `json:"rate_limited,omitempty"`
	Truncated      bool     `json:"truncated,omitempty"`
	FriendError    string   `json:"friend_error,omitempty"`
	CheckedFriends int      `json:"checked_friends,omitempty"`
	AlreadyTracked int      `json:"already_tracked,omitempty"`
	SkippedFriends int      `json:"skipped_friends,omitempty"`
}

type checkFriendsRequest struct {
	Login string `json:"login"`
	All   bool   `json:"all"`
}

type checkFriendsResponse struct {
	CheckedUsers   int      `json:"checked_users"`
	AddedFriends   []string `json:"added_friends"`
	SkippedPopular int      `json:"skipped_popular,omitempty"`
	RateLimited    bool     `json:"rate_limited,omitempty"`
	Truncated      bool     `json:"truncated,omitempty"`
	FriendError    string   `json:"friend_error,omitempty"`
	CheckedFriends int      `json:"checked_friends,omitempty"`
	AlreadyTracked int      `json:"already_tracked,omitempty"`
	SkippedFriends int      `json:"skipped_friends,omitempty"`
}

func friendCheckFeed(login string) string {
	return "friend-check:" + strings.ToLower(login)
}

func (p *Server) lastFriendCheck(ctx context.Context, login string) (time.Time, error) {
	var raw string
	err := p.db.QueryRowContext(ctx, `SELECT cursor FROM poll_cursors WHERE feed=?`, friendCheckFeed(login)).Scan(&raw)
	if err == sql.ErrNoRows || raw == "" {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, nil
	}
	return t.UTC(), nil
}

func (p *Server) markFriendChecked(ctx context.Context, login string, at time.Time) {
	_, _ = p.db.ExecContext(ctx, `INSERT INTO poll_cursors(feed,cursor) VALUES(?,?) ON CONFLICT(feed) DO UPDATE SET cursor=excluded.cursor`, friendCheckFeed(login), at.UTC().Format(time.RFC3339))
}

func isRateLimitError(err error) bool {
	var status *github.HTTPStatusError
	return errors.As(err, &status) && (status.StatusCode == http.StatusTooManyRequests || status.StatusCode == http.StatusForbidden)
}

func (p *Server) addUserHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "application/json" && !strings.HasPrefix(ct, "application/json;") {
		http.Error(w, "JSON required", http.StatusUnsupportedMediaType)
		return
	}
	var req addUserRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		http.Error(w, "invalid configuration", http.StatusBadRequest)
		return
	}
	var extra any
	if dec.Decode(&extra) != io.EOF {
		http.Error(w, "invalid configuration", http.StatusBadRequest)
		return
	}
	req.Login = strings.TrimSpace(req.Login)
	req.PollInterval = strings.TrimSpace(req.PollInterval)
	if !model.ValidSegment(req.Login) {
		http.Error(w, "invalid username", http.StatusBadRequest)
		return
	}
	if req.PollInterval != "" && req.PollInterval != "0" {
		if d, err := time.ParseDuration(req.PollInterval); err != nil || d < 0 {
			http.Error(w, "invalid poll interval", http.StatusBadRequest)
			return
		}
	}

	p.mu.Lock()
	initial, err := p.configView()
	p.mu.Unlock()
	if err != nil {
		http.Error(w, "cannot read configuration", http.StatusInternalServerError)
		return
	}
	existing := make(map[string]bool, len(initial.Users)+1)
	for _, u := range initial.Users {
		existing[strings.ToLower(u.Login)] = true
	}
	if existing[strings.ToLower(req.Login)] {
		http.Error(w, "person is already configured", http.StatusBadRequest)
		return
	}
	existing[strings.ToLower(req.Login)] = true

	settings := p.friendSettings(r.Context())
	resp := addUserResponse{Login: req.Login, AddedFriends: []string{}}
	candidates := []user{}
	completed := []string{}
	source := user{
		Login:        req.Login,
		PollInterval: req.PollInterval,
		Discover:     req.Discover,
	}

	if req.AutoAddFriends {
		timeout := friendLookupTimeout
		if settings.MaxDepth > 1 {
			timeout = 60 * time.Second
		}
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		client, err := github.NewPublic()
		if err != nil {
			resp.FriendError = "could not initialize GitHub client"
		} else {
			remaining := settings.MaxChecks
			bfsResp := p.expandFriendsBFS(ctx, client, []user{source}, existing, settings, &remaining, &candidates, &completed)
			resp.SkippedPopular = bfsResp.SkippedPopular > 0 && bfsResp.CheckedUsers == 1
			resp.RateLimited = bfsResp.RateLimited
			resp.Truncated = bfsResp.Truncated
			resp.FriendError = bfsResp.FriendError
			resp.CheckedFriends = bfsResp.CheckedFriends
			resp.AlreadyTracked = bfsResp.AlreadyTracked
			resp.SkippedFriends = bfsResp.SkippedFriends
		}
	}

	p.mu.Lock()
	v, err := p.configView()
	if err != nil {
		p.mu.Unlock()
		http.Error(w, "cannot read configuration", http.StatusInternalServerError)
		return
	}
	current := make(map[string]bool, len(v.Users)+1+len(candidates))
	for _, u := range v.Users {
		current[strings.ToLower(u.Login)] = true
	}
	if current[strings.ToLower(req.Login)] {
		p.mu.Unlock()
		http.Error(w, "person is already configured", http.StatusBadRequest)
		return
	}
	v.Users = append(v.Users, user{
		Login:               req.Login,
		PollInterval:        req.PollInterval,
		Discover:            req.Discover,
		Authenticated:       req.Authenticated,
		ExcludeRepositories: []string{},
	})
	current[strings.ToLower(req.Login)] = true

	addedFriends := []string{}
	for _, friend := range candidates {
		key := strings.ToLower(friend.Login)
		if current[key] {
			resp.AlreadyTracked++
			continue
		}
		current[key] = true
		v.Users = append(v.Users, friend)
		addedFriends = append(addedFriends, friend.Login)
	}
	resp.AddedFriends = addedFriends

	err = p.saveTargets(v)
	p.mu.Unlock()
	if err != nil {
		http.Error(w, "invalid configuration", http.StatusBadRequest)
		return
	}

	now := friendNow().UTC()
	for _, login := range completed {
		p.markFriendChecked(r.Context(), login, now)
	}

	jsonReply(w, resp)
}

func (p *Server) checkFriendsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "application/json" && !strings.HasPrefix(ct, "application/json;") {
		http.Error(w, "JSON required", http.StatusUnsupportedMediaType)
		return
	}
	var req checkFriendsRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	var extra any
	if dec.Decode(&extra) != io.EOF {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	req.Login = strings.TrimSpace(req.Login)
	if req.All {
		if req.Login != "" {
			http.Error(w, "specify either login or all", http.StatusBadRequest)
			return
		}
	} else if !model.ValidSegment(req.Login) {
		http.Error(w, "invalid username", http.StatusBadRequest)
		return
	}

	settings := p.friendSettings(r.Context())

	p.mu.Lock()
	v, err := p.configView()
	p.mu.Unlock()
	if err != nil {
		http.Error(w, "cannot read configuration", http.StatusInternalServerError)
		return
	}
	var targets []user
	if req.All {
		for _, u := range v.Users {
			if userDepth(u) < settings.MaxDepth {
				targets = append(targets, u)
			}
		}
	} else {
		var found *user
		for i := range v.Users {
			if strings.EqualFold(v.Users[i].Login, req.Login) {
				found = &v.Users[i]
				break
			}
		}
		if found == nil {
			http.Error(w, "person not found", http.StatusNotFound)
			return
		}
		if userDepth(*found) >= settings.MaxDepth {
			http.Error(w, "person is already at the configured scan depth limit", http.StatusBadRequest)
			return
		}
		targets = []user{*found}
	}

	timeout := friendLookupTimeout
	if (req.All && len(targets) > 1) || settings.MaxDepth > 1 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	resp, err := p.checkFriendsForUsers(ctx, targets, v.Users, settings, false)
	if err != nil {
		http.Error(w, "cannot save configuration", http.StatusInternalServerError)
		return
	}
	jsonReply(w, resp)
}

func (p *Server) checkFriendsForUsers(ctx context.Context, targets, allConfigured []user, settings friendScanSettings, respectSchedule bool) (checkFriendsResponse, error) {
	resp := checkFriendsResponse{AddedFriends: []string{}}
	if len(targets) == 0 {
		return resp, nil
	}
	client, err := github.NewPublic()
	if err != nil {
		resp.FriendError = "could not initialize GitHub client"
		return resp, nil
	}

	now := friendNow().UTC()
	var queue []user
	for _, target := range targets {
		if userDepth(target) >= settings.MaxDepth {
			continue
		}
		if respectSchedule {
			last, err := p.lastFriendCheck(ctx, target.Login)
			if err == nil && !last.IsZero() && now.Sub(last) < friendCheckPeriod {
				continue
			}
		}
		queue = append(queue, target)
	}
	if len(queue) == 0 {
		return resp, nil
	}

	existing := make(map[string]bool, len(allConfigured))
	for _, u := range allConfigured {
		existing[strings.ToLower(u.Login)] = true
	}

	remaining := settings.MaxChecks
	candidates := []user{}
	completedLogins := []string{}
	resp = p.expandFriendsBFS(ctx, client, queue, existing, settings, &remaining, &candidates, &completedLogins)

	addedFriends := []string{}
	if len(candidates) > 0 {
		p.mu.Lock()
		v, err := p.configView()
		if err != nil {
			p.mu.Unlock()
			return resp, err
		}
		current := make(map[string]bool, len(v.Users)+len(candidates))
		for _, u := range v.Users {
			current[strings.ToLower(u.Login)] = true
		}
		for _, friend := range candidates {
			key := strings.ToLower(friend.Login)
			if current[key] {
				resp.AlreadyTracked++
				continue
			}
			current[key] = true
			v.Users = append(v.Users, friend)
			addedFriends = append(addedFriends, friend.Login)
		}
		if len(addedFriends) > 0 {
			err = p.saveTargets(v)
		}
		p.mu.Unlock()
		if err != nil {
			return resp, err
		}
	}
	resp.AddedFriends = addedFriends

	markAt := friendNow().UTC()
	for _, login := range completedLogins {
		p.markFriendChecked(ctx, login, markAt)
	}
	return resp, nil
}

func (p *Server) expandFriendsBFS(ctx context.Context, client *github.Client, initial []user, existing map[string]bool, settings friendScanSettings, remainingChecks *int, candidates *[]user, completedLogins *[]string) checkFriendsResponse {
	resp := checkFriendsResponse{AddedFriends: []string{}}
	queue := append([]user(nil), initial...)
	scanned := make(map[string]bool, len(initial))

	for len(queue) > 0 {
		if ctx.Err() != nil {
			resp.Truncated = true
			break
		}
		target := queue[0]
		queue = queue[1:]
		depth := userDepth(target)
		if depth >= settings.MaxDepth {
			continue
		}
		key := strings.ToLower(target.Login)
		if scanned[key] {
			continue
		}
		scanned[key] = true

		beforeCount := len(*candidates)
		var userResp addUserResponse
		p.discoverUnpopularFriends(ctx, client, target, depth+1, existing, settings, remainingChecks, candidates, &userResp)
		resp.CheckedUsers++
		resp.CheckedFriends += userResp.CheckedFriends
		resp.AlreadyTracked += userResp.AlreadyTracked
		resp.SkippedFriends += userResp.SkippedFriends
		if userResp.SkippedPopular {
			resp.SkippedPopular++
		}
		if userResp.FriendError != "" && resp.FriendError == "" {
			resp.FriendError = userResp.FriendError
		}
		if userResp.RateLimited {
			resp.RateLimited = true
			break
		}
		if userResp.Truncated {
			resp.Truncated = true
			break
		}
		if userResp.FriendError == "" {
			*completedLogins = append(*completedLogins, target.Login)
		}
		// Queue newly discovered friends for the next hop if within scan depth.
		if depth+1 < settings.MaxDepth {
			for _, friend := range (*candidates)[beforeCount:] {
				queue = append(queue, friend)
			}
		}
	}
	return resp
}

func (p *Server) runDailyFriendChecks(ctx context.Context) {
	if friendCheckInitialDelay > 0 {
		timer := time.NewTimer(friendCheckInitialDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
	p.runScheduledFriendCheck(ctx)
	ticker := time.NewTicker(friendCheckTickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.runScheduledFriendCheck(ctx)
		}
	}
}

func (p *Server) runScheduledFriendCheck(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	p.mu.Lock()
	v, err := p.configView()
	p.mu.Unlock()
	if err != nil || len(v.Users) == 0 {
		return
	}
	settings := p.friendSettings(ctx)
	runCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	_, _ = p.checkFriendsForUsers(runCtx, v.Users, v.Users, settings, true)
}

func (p *Server) discoverUnpopularFriends(ctx context.Context, client *github.Client, source user, nextDepth int, existing map[string]bool, settings friendScanSettings, remainingChecks *int, candidates *[]user, resp *addUserResponse) {
	profile, err := fetchGitHubUserProfile(ctx, client, source.Login)
	if err != nil {
		if isRateLimitError(err) {
			resp.RateLimited = true
		} else {
			resp.FriendError = "could not inspect GitHub profile"
		}
		return
	}
	if profile.Followers+profile.Following >= settings.MaxConnections {
		resp.SkippedPopular = true
		return
	}
	friends, err := fetchGitHubUserFriends(ctx, client, source.Login, profile.Followers > 0, profile.Following > 0)
	if err != nil {
		if isRateLimitError(err) {
			resp.RateLimited = true
		} else {
			resp.FriendError = "could not list GitHub friends"
		}
		return
	}
	for _, friendLogin := range friends {
		key := strings.ToLower(friendLogin)
		if existing[key] {
			resp.AlreadyTracked++
			continue
		}
		if *remainingChecks <= 0 {
			resp.Truncated = true
			break
		}
		*remainingChecks--
		resp.CheckedFriends++
		fp, err := fetchGitHubUserProfile(ctx, client, friendLogin)
		if err != nil {
			if isRateLimitError(err) {
				resp.RateLimited = true
				break
			}
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				resp.Truncated = true
				break
			}
			resp.SkippedFriends++
			continue
		}
		if fp.Type != "" && !strings.EqualFold(fp.Type, "User") {
			resp.SkippedFriends++
			continue
		}
		if fp.Followers+fp.Following < settings.MaxConnections {
			existing[key] = true
			*candidates = append(*candidates, user{
				Login:               fp.Login,
				PollInterval:        source.PollInterval,
				Discover:            source.Discover,
				Authenticated:       false,
				AutoAdded:           true,
				AutoAddedDepth:      nextDepth,
				ExcludeRepositories: []string{},
			})
		} else {
			resp.SkippedFriends++
		}
	}
}
