package config

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"githubarchive/internal/model"
	"gopkg.in/yaml.v3"
)

type Config struct {
	TokenEnv     string
	PollInterval time.Duration
	DataRoot     string
	DatabaseRoot string
	Repositories []model.Repository
	Users        []model.User
	// ExplicitIntervals preserves the YAML spelling for panel edits. Keys
	// are owner/name for repositories and login for users. Absent means inherited.
	ExplicitIntervals map[string]string
}
type duration struct {
	value time.Duration
	text  string
}

func (d *duration) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.ScalarNode || (n.Tag != "!!str" && !(n.Tag == "!!int" && n.Value == "0")) {
		return fmt.Errorf("interval must be a duration string")
	}
	if n.Value == "0" {
		*d = duration{text: n.Value}
		return nil
	}
	v, err := time.ParseDuration(n.Value)
	if err != nil || v < 0 {
		return fmt.Errorf("invalid poll interval")
	}
	*d = duration{value: v, text: n.Value}
	return nil
}

type repoConfig struct {
	Owner        string   `yaml:"owner"`
	Name         string   `yaml:"name"`
	PollInterval duration `yaml:"poll_interval"`
}
type userConfig struct {
	Login                string   `yaml:"login"`
	PollInterval         duration `yaml:"poll_interval"`
	DiscoverRepositories bool     `yaml:"discover_repositories"`
	AuthenticatedEvents  bool     `yaml:"authenticated_events"`
	AutoAdded            bool     `yaml:"auto_added"`
	AutoAddedDepth       int      `yaml:"auto_added_depth"`
	ExcludeRepositories  []string `yaml:"exclude_repositories"`
}
type fileConfig struct {
	TokenEnv     string       `yaml:"token_env"`
	PollInterval duration     `yaml:"poll_interval"`
	DataRoot     string       `yaml:"data_root"`
	DatabaseRoot string       `yaml:"database_root"`
	Repositories []repoConfig `yaml:"repositories"`
	Users        []userConfig `yaml:"users"`
}

func hasToken(n *yaml.Node) bool {
	if n.Kind == yaml.ScalarNode {
		for _, prefix := range []string{"ghp_", "github_pat_", "gho_", "ghu_", "ghs_", "ghr_"} {
			if strings.Contains(n.Value, prefix) {
				return true
			}
		}
	}
	for _, c := range n.Content {
		if hasToken(c) {
			return true
		}
	}
	return false
}

func Load(path string) (Config, error) {
	return load(path)
}

// LoadForEditing validates a panel configuration without reading credentials.
func LoadForEditing(path string) (Config, error) {
	return load(path)
}

func load(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	return parse(b, os.Getenv("ARCHIVE_DATABASE_ROOT"))
}

// Loader avoids repeatedly decoding unchanged YAML on polling and refresh.
// Compare the bytes so even same-size edits within one clock tick are seen.
// Callers must treat the returned slices as read-only.
type Loader struct {
	mu       sync.Mutex
	raw      []byte
	override string
	config   Config
}

func (l *Loader) Load(path string) (Config, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	override := os.Getenv("ARCHIVE_DATABASE_ROOT")
	if l.raw != nil && bytes.Equal(raw, l.raw) && override == l.override {
		return l.config, nil
	}
	c, err := parse(raw, override)
	if err == nil {
		l.raw, l.override, l.config = raw, override, c
	}
	return c, err
}

func parse(b []byte, override string) (Config, error) {
	var node yaml.Node
	if err := yaml.Unmarshal(b, &node); err != nil {
		return Config{}, fmt.Errorf("invalid configuration: %w", err)
	}
	if hasToken(&node) {
		return Config{}, fmt.Errorf("configuration contains a token")
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	var f fileConfig
	if err := dec.Decode(&f); err != nil {
		return Config{}, fmt.Errorf("invalid configuration: %w", err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return Config{}, fmt.Errorf("multiple configuration documents")
		}
		return Config{}, fmt.Errorf("invalid configuration: %w", err)
	}
	if strings.TrimSpace(f.TokenEnv) == "" {
		f.TokenEnv = "GITHUB_TOKEN"
	}
	if strings.TrimSpace(f.DataRoot) == "" {
		return Config{}, fmt.Errorf("data_root is required")
	}
	root, err := filepath.Abs(f.DataRoot)
	if err != nil {
		return Config{}, fmt.Errorf("invalid data_root: %w", err)
	}
	interval := f.PollInterval.value
	if interval == 0 {
		interval = model.DefaultPollInterval
	}
	if strings.TrimSpace(override) != "" {
		f.DatabaseRoot = override
	}
	dbRoot := root
	if strings.TrimSpace(f.DatabaseRoot) != "" {
		dbRoot, err = filepath.Abs(f.DatabaseRoot)
		if err != nil {
			return Config{}, fmt.Errorf("invalid database_root: %w", err)
		}
	}
	c := Config{TokenEnv: f.TokenEnv, DataRoot: root, DatabaseRoot: dbRoot, PollInterval: interval, ExplicitIntervals: make(map[string]string)}
	if len(f.Repositories) == 0 && len(f.Users) == 0 {
		return Config{}, fmt.Errorf("at least one target is required")
	}
	seen := make(map[string]bool)
	for _, r := range f.Repositories {
		if !model.ValidSegment(r.Owner) || !model.ValidSegment(r.Name) {
			return Config{}, fmt.Errorf("invalid repository")
		}
		key := strings.ToLower(r.Owner + "/" + r.Name)
		if seen[key] {
			return Config{}, fmt.Errorf("duplicate repository")
		}
		seen[key] = true
		if r.PollInterval.text != "" {
			c.ExplicitIntervals[r.Owner+"/"+r.Name] = r.PollInterval.text
		}
		d := r.PollInterval.value
		if d == 0 {
			d = interval
		}
		c.Repositories = append(c.Repositories, model.Repository{Owner: r.Owner, Name: r.Name, PollInterval: d})
	}
	seen = make(map[string]bool)
	for _, u := range f.Users {
		if !model.ValidSegment(u.Login) {
			return Config{}, fmt.Errorf("invalid user")
		}
		key := strings.ToLower(u.Login)
		if seen[key] {
			return Config{}, fmt.Errorf("duplicate user")
		}
		seen[key] = true
		if u.PollInterval.text != "" {
			c.ExplicitIntervals[u.Login] = u.PollInterval.text
		}
		d := u.PollInterval.value
		if d == 0 {
			d = interval
		}
		excluded := make(map[string]bool, len(u.ExcludeRepositories))
		for _, name := range u.ExcludeRepositories {
			key := strings.ToLower(name)
			if !model.ValidSegment(name) || excluded[key] {
				return Config{}, fmt.Errorf("invalid or duplicate excluded repository")
			}
			excluded[key] = true
		}
		if u.AutoAddedDepth < 0 {
			return Config{}, fmt.Errorf("invalid auto_added_depth")
		}
		autoAdded := u.AutoAdded || u.AutoAddedDepth > 0
		autoDepth := u.AutoAddedDepth
		if autoAdded && autoDepth == 0 {
			autoDepth = 1
		}
		c.Users = append(c.Users, model.User{Login: u.Login, PollInterval: d, DiscoverRepositories: u.DiscoverRepositories, AuthenticatedEvents: u.AuthenticatedEvents, AutoAdded: autoAdded, AutoAddedDepth: autoDepth, ExcludeRepositories: u.ExcludeRepositories})
	}
	return c, nil
}
