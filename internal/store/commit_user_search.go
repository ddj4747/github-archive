package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/binary"
	"hash/maphash"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"
)

// CommitUserQuery selects one page of commit users. Field is empty or one of
// email, name, login and repository.
type CommitUserQuery struct {
	Search, Kind, Field string
	Limit, Offset       int
}

type CommitUserDomain struct {
	Domain string `json:"domain"`
	Users  int    `json:"users"`
}

const (
	fieldName = iota
	fieldEmail
	fieldRepository
	fieldCount
)

// CommitUserIndex answers commit-user searches from memory. The evidence
// tables only ever gain rows, so each refresh reads just the rows added since
// the last one. Every distinct name, email and repository is tested once per
// search, however many commits mention it.
type CommitUserIndex struct {
	mu     sync.Mutex
	fields [fieldCount]fieldValues
	users  []indexedUser
	lookup [3]map[string]uint32

	// Pushers by hashed repository and commit. Few commits have a second one.
	seed      maphash.Seed
	links     map[uint64]uint32
	moreLinks map[uint64][]uint32

	evidenceRow, linkRow, pushRow int64
	domains                       []CommitUserDomain
	domainUsers                   int

	ready       atomic.Bool
	done, total atomic.Int64
}

type fieldValues struct {
	raw    map[string]uint32
	folded map[string]uint32
	values []string
}

type indexedUser struct {
	group  int
	value  string
	fields [fieldCount][]uint32
}

func NewCommitUserIndex() *CommitUserIndex {
	x := &CommitUserIndex{}
	x.reset()
	return x
}

func (x *CommitUserIndex) reset() {
	x.users, x.domains, x.domainUsers = nil, nil, 0
	x.evidenceRow, x.linkRow, x.pushRow = 0, 0, 0
	x.seed = maphash.MakeSeed()
	x.links, x.moreLinks = map[uint64]uint32{}, map[uint64][]uint32{}
	for i := range x.lookup {
		x.lookup[i] = map[string]uint32{}
	}
	for i := range x.fields {
		x.fields[i] = fieldValues{raw: map[string]uint32{}, folded: map[string]uint32{}}
	}
}

// Ready reports whether the first full read has finished.
func (x *CommitUserIndex) Ready() bool { return x.ready.Load() }

// Progress is the share of the first read completed, from 0 to 1.
func (x *CommitUserIndex) Progress() float64 {
	total := x.total.Load()
	if total == 0 {
		return 0
	}
	return min(float64(x.done.Load())/float64(total), 1)
}

// Domains lists the most common email domains by number of email identities.
func (x *CommitUserIndex) Domains() []CommitUserDomain {
	if !x.ready.Load() || !x.mu.TryLock() {
		return nil
	}
	defer x.mu.Unlock()
	if x.domainUsers != len(x.users) {
		counts := map[string]int{}
		for _, u := range x.users {
			if u.group != 1 {
				continue
			}
			if at := strings.LastIndexByte(u.value, '@'); at >= 0 && at+1 < len(u.value) {
				counts[strings.ToLower(u.value[at+1:])]++
			}
		}
		x.domains = make([]CommitUserDomain, 0, len(counts))
		for domain, n := range counts {
			x.domains = append(x.domains, CommitUserDomain{domain, n})
		}
		slices.SortFunc(x.domains, func(a, b CommitUserDomain) int {
			return cmp.Or(cmp.Compare(b.Users, a.Users), cmp.Compare(a.Domain, b.Domain))
		})
		x.domains = slices.Clip(slices.Clone(x.domains[:min(len(x.domains), 8)]))
		x.domainUsers = len(x.users)
	}
	return x.domains
}

func (f *fieldValues) id(raw []byte) uint32 {
	if id, ok := f.raw[string(raw)]; ok {
		return id
	}
	value := string(raw)
	folded := strings.ToLower(value)
	id, ok := f.folded[folded]
	if !ok {
		id = uint32(len(f.values))
		f.values = append(f.values, folded)
		f.folded[folded] = id
	}
	f.raw[value] = id
	return id
}

func (x *CommitUserIndex) user(group int, value []byte) uint32 {
	if id, ok := x.lookup[group][string(value)]; ok {
		return id
	}
	id := uint32(len(x.users))
	x.users = append(x.users, indexedUser{group: group, value: string(value)})
	x.lookup[group][x.users[id].value] = id
	return id
}

func (x *CommitUserIndex) add(user uint32, field int, value uint32) {
	list := &x.users[user].fields[field]
	if at, found := slices.BinarySearch(*list, value); !found {
		*list = slices.Insert(*list, at, value)
	}
}

func (x *CommitUserIndex) commitKey(repository uint32, sha []byte) uint64 {
	var h maphash.Hash
	h.SetSeed(x.seed)
	var prefix [4]byte
	binary.LittleEndian.PutUint32(prefix[:], repository)
	h.Write(prefix[:])
	h.Write(sha)
	return h.Sum64()
}

func (x *CommitUserIndex) link(key uint64, user uint32) {
	first, ok := x.links[key]
	if !ok {
		x.links[key] = user
	} else if first != user && !slices.Contains(x.moreLinks[key], user) {
		x.moreLinks[key] = append(x.moreLinks[key], user)
	}
}

// Refresh reads rows added since the last call. Repeating rows is harmless,
// so a canceled refresh simply starts again from the same position.
func (x *CommitUserIndex) Refresh(ctx context.Context, db *sql.DB) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var evidence, links, pushes int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT max(rowid) FROM commit_user_evidence),0),
		COALESCE((SELECT max(rowid) FROM commit_user_push_links),0),COALESCE((SELECT max(rowid) FROM commit_user_pushes),0)`).
		Scan(&evidence, &links, &pushes); err != nil {
		return err
	}
	// Rows are never deleted, but VACUUM may renumber them.
	if evidence < x.evidenceRow || links < x.linkRow || pushes < x.pushRow {
		x.ready.Store(false)
		x.reset()
	}
	first := x.evidenceRow == 0
	if !x.ready.Load() {
		x.done.Store(0)
		x.total.Store(evidence + links + pushes)
	}
	read := func(q string, args []any, columns int, row func([]sql.RawBytes)) error {
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		values := make([]sql.RawBytes, columns)
		targets := make([]any, columns)
		for i := range values {
			targets[i] = &values[i]
		}
		for n := int64(1); rows.Next(); n++ {
			if err := rows.Scan(targets...); err != nil {
				return err
			}
			row(values)
			if n%1024 == 0 {
				x.done.Add(1024)
			}
		}
		return rows.Err()
	}
	var buffer []byte
	repository := func(owner, name []byte) uint32 {
		buffer = append(append(append(buffer[:0], owner...), '/'), name...)
		return x.fields[fieldRepository].id(buffer)
	}
	pusher := func(login []byte) uint32 {
		buffer = append(buffer[:0], login...)
		for i, c := range buffer {
			if c >= 'A' && c <= 'Z' {
				buffer[i] = c + 'a' - 'A'
			}
		}
		return x.user(0, buffer)
	}
	identify := func(user uint32, person, email []byte) {
		if len(person) > 0 {
			x.add(user, fieldName, x.fields[fieldName].id(person))
		}
		if len(email) > 0 {
			x.add(user, fieldEmail, x.fields[fieldEmail].id(email))
		}
	}

	if pushes > x.pushRow {
		if err := read(`SELECT login,owner,name FROM commit_user_pushes WHERE rowid>? AND login<>''`, []any{x.pushRow}, 3, func(v []sql.RawBytes) {
			user := pusher(v[0])
			x.add(user, fieldRepository, repository(v[1], v[2]))
		}); err != nil {
			return err
		}
	}
	type newLink struct {
		user             uint32
		owner, name, sha string
	}
	var added []newLink
	if links > x.linkRow {
		if err := read(`SELECT login,owner,name,sha FROM commit_user_push_links WHERE rowid>? AND login<>''`, []any{x.linkRow}, 4, func(v []sql.RawBytes) {
			user, repo := pusher(v[0]), repository(v[1], v[2])
			x.add(user, fieldRepository, repo)
			x.link(x.commitKey(repo, v[3]), user)
			if !first {
				added = append(added, newLink{user, string(v[1]), string(v[2]), string(v[3])})
			}
		}); err != nil {
			return err
		}
	}
	// A new link may point at evidence that was read by an earlier refresh.
	for _, l := range added {
		if err := read(`SELECT person,email FROM commit_user_evidence WHERE owner=? AND name=? AND sha=?`, []any{l.owner, l.name, l.sha}, 2, func(v []sql.RawBytes) {
			identify(l.user, v[0], v[1])
		}); err != nil {
			return err
		}
	}
	if evidence > x.evidenceRow {
		// The first read walks the primary key, which covers these columns.
		q, args := `SELECT person,email,owner,name,sha FROM commit_user_evidence`, []any(nil)
		if !first {
			q, args = q+` WHERE rowid>?`, []any{x.evidenceRow}
		}
		if err := read(q, args, 5, func(v []sql.RawBytes) {
			repo := repository(v[2], v[3])
			group, value := 1, v[1]
			if len(value) == 0 {
				group, value = 2, v[0]
			}
			if len(value) > 0 {
				user := x.user(group, value)
				identify(user, v[0], v[1])
				x.add(user, fieldRepository, repo)
			}
			key := x.commitKey(repo, v[4])
			if user, ok := x.links[key]; ok {
				identify(user, v[0], v[1])
				for _, user := range x.moreLinks[key] {
					identify(user, v[0], v[1])
				}
			}
		}); err != nil {
			return err
		}
	}
	x.evidenceRow, x.linkRow, x.pushRow = evidence, links, pushes
	x.ready.Store(true)
	return nil
}

// A searchTerm without wildcards matches anywhere in a value. With wildcards
// it must match the whole value, one word of a name, or either half of an
// owner/repository pair.
type searchTerm struct {
	text    string
	pattern []rune
	exclude bool
}

const (
	anyText rune = -1
	anyRune rune = -2
)

// parseSearch splits on spaces. Double quotes keep a phrase together, a
// leading minus excludes, and a backslash makes the next character literal.
func parseSearch(search string) []searchTerm {
	var terms []searchTerm
	var pattern []rune
	var exclude, quoted, started, wild bool
	flush := func() {
		if len(pattern) > 0 {
			term := searchTerm{exclude: exclude}
			if wild {
				term.pattern = pattern
			} else {
				term.text = string(pattern)
			}
			terms = append(terms, term)
		} else if exclude {
			terms = append(terms, searchTerm{text: "-"})
		}
		pattern, exclude, started, wild = nil, false, false, false
	}
	runes := []rune(strings.ToLower(search))
	for i := 0; i < len(runes); i++ {
		c := runes[i]
		switch {
		case c == '\\' && i+1 < len(runes) && strings.ContainsRune(`*?"\-`, runes[i+1]):
			i++
			pattern = append(pattern, runes[i])
		case c == '"':
			quoted = !quoted
		case unicode.IsSpace(c) && !quoted:
			flush()
			continue
		case c == '-' && !started && !quoted:
			exclude = true
		case c == '*':
			wild = true
			if len(pattern) == 0 || pattern[len(pattern)-1] != anyText {
				pattern = append(pattern, anyText)
			}
		case c == '?':
			wild = true
			pattern = append(pattern, anyRune)
		default:
			pattern = append(pattern, c)
		}
		started = true
	}
	flush()
	return terms
}

func (t searchTerm) hasSlash() bool {
	return strings.Contains(t.text, "/") || slices.Contains(t.pattern, '/')
}

func (t searchTerm) matches(field int, value string) bool {
	if t.pattern == nil {
		return strings.Contains(value, t.text)
	}
	if matchPattern(t.pattern, value) {
		return true
	}
	switch field {
	case fieldName:
		for word := range strings.FieldsSeq(value) {
			if len(word) < len(value) && matchPattern(t.pattern, word) {
				return true
			}
		}
	case fieldRepository:
		owner, name, _ := strings.Cut(value, "/")
		return matchPattern(t.pattern, owner) || matchPattern(t.pattern, name)
	}
	return false
}

// matchPattern backtracks only to the latest any-text wildcard, so its cost
// is bounded by the pattern length times the value length.
func matchPattern(pattern []rune, value string) bool {
	p, v, star, resume := 0, 0, -1, 0
	for v < len(value) {
		c, size := utf8.DecodeRuneInString(value[v:])
		switch {
		case p < len(pattern) && pattern[p] == anyText:
			star, resume = p, v
			p++
		case p < len(pattern) && (pattern[p] == anyRune || pattern[p] == c):
			p++
			v += size
		case star >= 0:
			_, skip := utf8.DecodeRuneInString(value[resume:])
			resume += skip
			p, v = star+1, resume
		default:
			return false
		}
	}
	for p < len(pattern) && pattern[p] == anyText {
		p++
	}
	return p == len(pattern)
}

// searched lists the fields a term applies to. A bare word does not search
// repositories: everyone who committed to a person's repository would match
// that person's name. A slash or the repository field asks for them.
func (t searchTerm) searched(field string) (login bool, fields [fieldCount]bool) {
	switch field {
	case "email":
		fields[fieldEmail] = true
	case "name":
		fields[fieldName] = true
	case "login":
		login = true
	case "repository":
		fields[fieldRepository] = true
	default:
		login, fields[fieldName], fields[fieldEmail], fields[fieldRepository] = true, true, true, t.hasSlash()
	}
	return login, fields
}

type chosenUser struct {
	group int
	value string
}

// find ranks people whose own login, name or email matches ahead of people
// found through commits they pushed for others. Order is otherwise stable.
func (x *CommitUserIndex) find(terms []searchTerm, q CommitUserQuery) ([]chosenUser, int) {
	x.mu.Lock()
	defer x.mu.Unlock()
	type compiled struct {
		searchTerm
		login bool
		hits  [fieldCount][]bool
	}
	compiledTerms := make([]compiled, len(terms))
	for i, term := range terms {
		c := compiled{searchTerm: term}
		var searched [fieldCount]bool
		c.login, searched = term.searched(q.Field)
		for field, on := range searched {
			if !on {
				continue
			}
			c.hits[field] = make([]bool, len(x.fields[field].values))
			for id, value := range x.fields[field].values {
				c.hits[field][id] = term.matches(field, value)
			}
		}
		compiledTerms[i] = c
	}
	exact := strings.ToLower(strings.Trim(strings.TrimSpace(q.Search), `"`))
	exactName, hasName := x.fields[fieldName].folded[exact]
	exactEmail, hasEmail := x.fields[fieldEmail].folded[exact]

	type match struct {
		user uint32
		rank int8
	}
	var found []match
users:
	for id := range x.users {
		u := &x.users[id]
		if q.Kind == "pusher" && u.group != 0 || q.Kind == "identity" && u.group == 0 {
			continue
		}
		rank := int8(1)
		for _, term := range compiledTerms {
			own := u.group == 0 && term.login && term.matches(-1, u.value)
			via := false
			for field, hits := range term.hits {
				if hits == nil || own {
					continue
				}
				if slices.ContainsFunc(u.fields[field], func(value uint32) bool { return hits[value] }) {
					if u.group != 0 && field != fieldRepository {
						own = true
					} else {
						via = true
					}
				}
			}
			if term.exclude == (own || via) {
				continue users
			}
			if !term.exclude && !own {
				rank = 2
			}
		}
		if rank == 1 {
			_, named := slices.BinarySearch(u.fields[fieldName], exactName)
			_, mailed := slices.BinarySearch(u.fields[fieldEmail], exactEmail)
			if u.group == 0 && u.value == exact || u.group != 0 && (hasName && named || hasEmail && mailed) {
				rank = 0
			}
		}
		found = append(found, match{uint32(id), rank})
	}
	slices.SortFunc(found, func(a, b match) int {
		ua, ub := &x.users[a.user], &x.users[b.user]
		return cmp.Or(cmp.Compare(a.rank, b.rank), cmp.Compare(ua.group, ub.group), strings.Compare(ua.value, ub.value))
	})
	page := []chosenUser{}
	for _, m := range found[min(q.Offset, len(found)):min(q.Offset+q.Limit, len(found))] {
		page = append(page, chosenUser{x.users[m.user].group, x.users[m.user].value})
	}
	return page, len(found)
}

// explain records which names, emails and repositories satisfied the search.
func explain(u *CommitUser, terms []searchTerm, field string) {
	seen := map[string]bool{}
	for _, term := range terms {
		if term.exclude {
			continue
		}
		_, fields := term.searched(field)
		check := func(kind int, value string) {
			if fields[kind] && len(u.Matched) < 4 && !seen[value] && value != u.Name && term.matches(kind, strings.ToLower(value)) {
				seen[value] = true
				u.Matched = append(u.Matched, value)
			}
		}
		for _, email := range u.Emails {
			check(fieldEmail, email.Email)
		}
		for _, name := range u.Names {
			check(fieldName, name)
		}
		for _, repository := range u.Repositories {
			check(fieldRepository, repository)
		}
	}
}
