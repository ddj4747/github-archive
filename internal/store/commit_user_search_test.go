package store

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func searchFixture(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	_, err = s.db.Exec(`INSERT INTO commit_user_evidence VALUES
		('kowalski','site','c1','author','Anna Kowalski','anna@gmail.com','2024-01-01T00:00:00Z','git','','s'),
		('kowalski','site','c2','author','Bob Stone','bob@corp.example','2024-01-02T00:00:00Z','git','','s'),
		('acme','tool_kit','c3','author','Łucja Żak','LUCJA@Gmail.com','2024-01-03T00:00:00Z','git','','s'),
		('acme','tool_kit','c4','author','Eve','eve@gmail.com.example','2024-01-04T00:00:00Z','git','','s'),
		('acme','tool_kit','c5','author','No Email','','2024-01-05T00:00:00Z','git','','s');
		INSERT INTO commit_user_push_links VALUES('kowalski','site','e1','Zed','c1','2024-01-01T00:00:00Z'),
			('kowalski','site','e2','anna-k','c2','2024-01-01T00:00:00Z');`)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func labels(p CommitUserPage) string {
	var out []string
	for _, u := range p.Items {
		label := u.Name
		if u.Kind == "pusher" {
			label = "@" + u.Login
		}
		out = append(out, label)
	}
	return strings.Join(out, ",")
}

func TestCommitUserSearchSyntax(t *testing.T) {
	s, ctx := searchFixture(t), context.Background()
	x := NewCommitUserIndex()
	if err := x.Refresh(ctx, s.db); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ search, field, kind, want string }{
		// A name finds that person first, not everyone in their repositories.
		{"kowalski", "", "", "Anna Kowalski,@zed"},
		{"kowalski", "repository", "", "@anna-k,@zed,Anna Kowalski,Bob Stone"},
		{"kowalski/site", "", "identity", "Anna Kowalski,Bob Stone"},
		{"kowalski/*", "", "identity", "Anna Kowalski,Bob Stone"},
		{"tool_*", "repository", "identity", "Łucja Żak,Eve,No Email"},
		{"anna kowalski", "", "", "Anna Kowalski,@zed"},
		{`"kowalski anna"`, "", "", ""},
		{"łucja", "", "", "Łucja Żak"},
		{"*@gmail.com", "", "identity", "Łucja Żak,Anna Kowalski"},
		{"*@gmail.com", "", "", "Łucja Żak,Anna Kowalski,@zed"},
		{"*@gmail.*", "", "identity", "Łucja Żak,Anna Kowalski,Eve"},
		{"@gmail.com", "email", "identity", "Łucja Żak,Anna Kowalski,Eve"},
		{"*@gmail.com -anna", "", "identity", "Łucja Żak"},
		{"-*@gmail.com", "", "identity", "Bob Stone,Eve,No Email"},
		{"b?b@*", "", "", "Bob Stone,@anna-k"},
		{"kow*", "name", "identity", "Anna Kowalski"},
		{"anna*", "login", "", "@anna-k"},
		{"%", "", "", ""},
		{`\*`, "", "", ""},
		{"_", "repository", "", "Łucja Żak,Eve,No Email"},
		{"zed", "email", "", ""},
	} {
		p, err := x.Query(ctx, s.db, CommitUserQuery{Search: tc.search, Field: tc.field, Kind: tc.kind, Limit: 50})
		if err != nil || labels(p) != tc.want || p.Total != len(p.Items) {
			t.Errorf("%q field=%q kind=%q: got %q total %d, want %q (%v)", tc.search, tc.field, tc.kind, labels(p), p.Total, tc.want, err)
		}
	}
	p, err := x.Query(ctx, s.db, CommitUserQuery{Search: "*@gmail.com", Kind: "pusher", Limit: 50})
	if err != nil || len(p.Items) != 1 || !slices.Equal(p.Items[0].Matched, []string{"anna@gmail.com"}) {
		t.Fatalf("matched values: %+v %v", p.Items, err)
	}
	if domains := x.Domains(); len(domains) != 3 || domains[0] != (CommitUserDomain{"gmail.com", 2}) {
		t.Fatalf("domains: %+v", domains)
	}
}

// Links and evidence can arrive in either order after the index was built.
func TestCommitUserIndexFollowsNewRows(t *testing.T) {
	s, ctx := searchFixture(t), context.Background()
	x := NewCommitUserIndex()
	check := func(search, want string) {
		t.Helper()
		if err := x.Refresh(ctx, s.db); err != nil {
			t.Fatal(err)
		}
		p, err := x.Query(ctx, s.db, CommitUserQuery{Search: search, Kind: "pusher", Limit: 50})
		if err != nil || labels(p) != want {
			t.Fatalf("%q: got %q, want %q (%v)", search, labels(p), want, err)
		}
	}
	check("lucja@gmail.com", "")
	if _, err := s.db.Exec(`INSERT INTO commit_user_push_links VALUES('ACME','tool_kit','e3','Late','c3','')`); err != nil {
		t.Fatal(err)
	}
	check("lucja@gmail.com", "@late")
	if _, err := s.db.Exec(`INSERT INTO commit_user_push_links VALUES('acme','tool_kit','e4','Early','c9',''),('acme','tool_kit','e5','Second','c9','')`); err != nil {
		t.Fatal(err)
	}
	check("new@person.example", "")
	if _, err := s.db.Exec(`INSERT INTO commit_user_evidence VALUES('acme','Tool_Kit','c9','author','New','new@person.example','','git','','')`); err != nil {
		t.Fatal(err)
	}
	check("new@person.example", "@early,@second")
	if _, err := s.db.Exec(`INSERT INTO commit_user_pushes(owner,name,event_id,login) VALUES('acme','other','e6','PushOnly')`); err != nil {
		t.Fatal(err)
	}
	check("pushonly", "@pushonly")
	check("acme/other", "@pushonly")
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if x.Refresh(canceled, s.db) == nil {
		t.Fatal("canceled refresh succeeded")
	}
	check("pushonly", "@pushonly")
}

func TestMatchPattern(t *testing.T) {
	for _, tc := range []struct {
		pattern, value string
		want           bool
	}{
		{"*", "", true}, {"a*b*c", "a__b__b_c", true}, {"a*b*c", "a__b__b_", false},
		{"?ucja", "łucja", true}, {"*?", "", false}, {"*.com", "a.com.b", false}, {"**a", "ba", true},
	} {
		if got := parseSearch(tc.pattern)[0].matches(fieldEmail, tc.value); got != tc.want {
			t.Errorf("%q against %q: %v", tc.pattern, tc.value, got)
		}
	}
}
