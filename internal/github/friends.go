package github

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
)

// UserProfile holds public GitHub user metadata used to evaluate popularity.
type UserProfile struct {
	Login     string `json:"login"`
	Type      string `json:"type"`
	Followers int    `json:"followers"`
	Following int    `json:"following"`
}

// GetUserProfile fetches a public GitHub user profile without retrying rate limits.
func GetUserProfile(ctx context.Context, client *Client, login string) (UserProfile, error) {
	login = strings.TrimSpace(login)
	if !validSegment(login) {
		return UserProfile{}, errors.New("invalid GitHub username")
	}
	u := client.base.ResolveReference(&url.URL{Path: "/users/" + login})
	body, _, err := client.getPageWithRetries(ctx, u, 0)
	if err != nil {
		return UserProfile{}, err
	}
	var profile UserProfile
	if err := json.Unmarshal(body, &profile); err != nil || !validSegment(profile.Login) || profile.Followers < 0 || profile.Following < 0 {
		return UserProfile{}, errors.New("invalid GitHub user profile response")
	}
	return profile, nil
}

// ListUserFriends returns up to 100 followers and up to 100 following logins,
// deduplicated case-insensitively and excluding the user themselves.
func ListUserFriends(ctx context.Context, client *Client, login string, includeFollowers, includeFollowing bool) ([]string, error) {
	login = strings.TrimSpace(login)
	if !validSegment(login) {
		return nil, errors.New("invalid GitHub username")
	}
	seen := map[string]bool{strings.ToLower(login): true}
	friends := []string{}
	addRelation := func(relation string) error {
		params := url.Values{"per_page": {"100"}}
		u := client.base.ResolveReference(&url.URL{Path: "/users/" + login + "/" + relation, RawQuery: params.Encode()})
		body, _, err := client.getPageWithRetries(ctx, u, 0)
		if err != nil {
			return err
		}
		var items []struct {
			Login string `json:"login"`
			Type  string `json:"type"`
		}
		if err := json.Unmarshal(body, &items); err != nil || items == nil || len(items) > 100 {
			return errors.New("invalid GitHub user relation response")
		}
		for _, item := range items {
			if !validSegment(item.Login) {
				continue
			}
			if item.Type != "" && !strings.EqualFold(item.Type, "User") {
				continue
			}
			key := strings.ToLower(item.Login)
			if seen[key] {
				continue
			}
			seen[key] = true
			friends = append(friends, item.Login)
		}
		return nil
	}
	if includeFollowers {
		if err := addRelation("followers"); err != nil {
			return nil, err
		}
	}
	if includeFollowing {
		if err := addRelation("following"); err != nil {
			return nil, err
		}
	}
	return friends, nil
}
