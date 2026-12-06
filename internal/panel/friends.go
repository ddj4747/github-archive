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
	// maxUnpopularConnections is the exclusive threshold for followers + following.
	maxUnpopularConnections = 100
	// maxFriendChecks caps unauthenticated profile lookups during a single run.
	maxFriendChecks = 40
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

	resp := addUserResponse{Login: req.Login, AddedFriends: []string{}}
	candidates := []user{}
	source := user{
		Login:        req.Login,
		PollInterval: req.PollInterval,
		Discover:     req.Discover,
	}

	if req.AutoAddFriends {
		ctx, cancel := context.WithTimeout(r.Context(), friendLookupTimeout)
		defer cancel()
		client, err := github.NewPublic()
		if err != nil {
			resp.FriendError = "could not initialize GitHub client"
		} else {
			remaining := maxFriendChecks
			p.discoverUnpopularFriends(ctx, client, source, existing, &remaining, &candidates, &resp)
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
	if req.AutoAddFriends && !resp.RateLimited && !resp.Truncated && resp.FriendError == "" {
		p.markFriendChecked(r.Context(), req.Login, now)
	}
	for _, login := range addedFriends {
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

	p.mu.Lock()
	v, err := p.configView()
	p.mu.Unlock()
	if err != nil {
		http.Error(w, "cannot read configuration", http.StatusInternalServerError)
		return
	}
	var targets []user
	if req.All {
		targets = append([]user(nil), v.Users...)
	} else {
		for _, u := range v.Users {
			if strings.EqualFold(u.Login, req.Login) {
				targets = []user{u}
				break
			}
		}
		if len(targets) == 0 {
			http.Error(w, "person not found", http.StatusNotFound)
			return
		}
	}

	timeout := friendLookupTimeout
	if req.All && len(targets) > 1 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	resp, err := p.checkFriendsForUsers(ctx, targets, v.Users, false)
	if err != nil {
		http.Error(w, "cannot save configuration", http.StatusInternalServerError)
		return
	}
	jsonReply(w, resp)
}

func (p *Server) checkFriendsForUsers(ctx context.Context, targets, allConfigured []user, respectSchedule bool) (checkFriendsResponse, error) {
	resp := checkFriendsResponse{AddedFriends: []string{}}
	if len(targets) == 0 {
		return resp, nil
	}
	client, err := github.NewPublic()
	if err != nil {
		resp.FriendError = "could not initialize GitHub client"
		return resp, nil
	}

	existing := make(map[string]bool, len(allConfigured))
	for _, u := range allConfigured {
		existing[strings.ToLower(u.Login)] = true
	}

	remaining := maxFriendChecks
	candidates := []user{}
	completedLogins := []string{}
	now := friendNow().UTC()

	for _, target := range targets {
		if ctx.Err() != nil {
			resp.Truncated = true
			break
		}
		if respectSchedule {
			last, err := p.lastFriendCheck(ctx, target.Login)
			if err == nil && !last.IsZero() && now.Sub(last) < friendCheckPeriod {
				continue
			}
		}
		var userResp addUserResponse
		p.discoverUnpopularFriends(ctx, client, target, existing, &remaining, &candidates, &userResp)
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
			completedLogins = append(completedLogins, target.Login)
		}
	}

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
	for _, login := range addedFriends {
		p.markFriendChecked(ctx, login, markAt)
	}
	return resp, nil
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
	runCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	_, _ = p.checkFriendsForUsers(runCtx, v.Users, v.Users, true)
}

func (p *Server) discoverUnpopularFriends(ctx context.Context, client *github.Client, source user, existing map[string]bool, remainingChecks *int, candidates *[]user, resp *addUserResponse) {
	profile, err := fetchGitHubUserProfile(ctx, client, source.Login)
	if err != nil {
		if isRateLimitError(err) {
			resp.RateLimited = true
		} else {
			resp.FriendError = "could not inspect GitHub profile"
		}
		return
	}
	if profile.Followers+profile.Following >= maxUnpopularConnections {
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
		if fp.Followers+fp.Following < maxUnpopularConnections {
			existing[key] = true
			*candidates = append(*candidates, user{
				Login:               fp.Login,
				PollInterval:        source.PollInterval,
				Discover:            source.Discover,
				Authenticated:       false,
				ExcludeRepositories: []string{},
			})
		} else {
			resp.SkippedFriends++
		}
	}
}
