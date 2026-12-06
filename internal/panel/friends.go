package panel

import (
	"context"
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
	// maxFriendChecks caps unauthenticated profile lookups during a single add.
	maxFriendChecks = 40
	// friendLookupTimeout bounds how long adding a person waits on GitHub API calls.
	friendLookupTimeout = 15 * time.Second
)

var (
	fetchGitHubUserProfile = github.GetUserProfile
	fetchGitHubUserFriends = github.ListUserFriends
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

	if req.AutoAddFriends {
		ctx, cancel := context.WithTimeout(r.Context(), friendLookupTimeout)
		defer cancel()
		client, err := github.NewPublic()
		if err != nil {
			resp.FriendError = "could not initialize GitHub client"
		} else {
			p.discoverUnpopularFriends(ctx, client, req, existing, &candidates, &resp)
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	v, err := p.configView()
	if err != nil {
		http.Error(w, "cannot read configuration", http.StatusInternalServerError)
		return
	}
	current := make(map[string]bool, len(v.Users)+1+len(candidates))
	for _, u := range v.Users {
		current[strings.ToLower(u.Login)] = true
	}
	if current[strings.ToLower(req.Login)] {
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

	if err := p.saveTargets(v); err != nil {
		http.Error(w, "invalid configuration", http.StatusBadRequest)
		return
	}
	jsonReply(w, resp)
}

func (p *Server) discoverUnpopularFriends(ctx context.Context, client *github.Client, req addUserRequest, existing map[string]bool, candidates *[]user, resp *addUserResponse) {
	profile, err := fetchGitHubUserProfile(ctx, client, req.Login)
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
	friends, err := fetchGitHubUserFriends(ctx, client, req.Login, profile.Followers > 0, profile.Following > 0)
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
		if resp.CheckedFriends >= maxFriendChecks {
			resp.Truncated = true
			break
		}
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
				PollInterval:        req.PollInterval,
				Discover:            req.Discover,
				Authenticated:       false,
				ExcludeRepositories: []string{},
			})
		} else {
			resp.SkippedFriends++
		}
	}
}
