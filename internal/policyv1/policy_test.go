package policyv1

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/doketfire/doketfire/internal/authn"
	"github.com/doketfire/doketfire/internal/queryv1"
	"github.com/doketfire/doketfire/internal/schema"
)

const policyYAML = `
version: 1
project: policy
tables:
  posts:
    fields:
      title:
        type: text
        required: true
      author_id:
        type: uuid
      tenant_id:
        type: text
      published:
        type: boolean
        default: false
      secret:
        type: text
        permissions:
          read: "request.auth != null && request.auth.role == 'admin'"
          write: "request.auth != null && request.auth.role == 'admin'"
    permissions:
      list: "resource.published == true || (request.auth != null && request.auth.role == 'admin')"
      read: "resource.published == true || (request.auth != null && (request.auth.id == resource.author_id || request.auth.role == 'admin'))"
      create: "request.auth != null"
      update: "request.auth != null && (request.auth.id == resource.author_id || request.auth.role == 'admin')"
      delete: "request.auth != null && request.auth.role == 'admin'"
      count: "request.auth != null"
      aggregate: "request.auth != null && resource.tenant_id == request.auth.claims.tenant"
  locked:
    fields:
      title: { type: text }
`

func testSchema(t *testing.T) *schema.Schema {
	t.Helper()
	s, err := schema.Parse(strings.NewReader(policyYAML))
	if err != nil {
		t.Fatalf("schema.Parse: %v", err)
	}
	return s
}

func testEngine(t *testing.T) (*Engine, *schema.Schema) {
	t.Helper()
	s := testSchema(t)
	e, err := New(s)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return e, s
}

func table(t *testing.T, s *schema.Schema, name string) *schema.Table {
	t.Helper()
	got, ok := s.Table(name)
	if !ok {
		t.Fatalf("missing table %q", name)
	}
	return got
}

func TestCompileListFoldsAuthValues(t *testing.T) {
	t.Parallel()
	e, s := testEngine(t)
	posts := table(t, s, "posts")

	anonymous, err := e.CompileList(posts, authn.Principal{})
	if err != nil {
		t.Fatalf("CompileList anonymous: %v", err)
	}
	if got := anonymous.Filter.String(); !strings.Contains(got, "published") || strings.Contains(got, "request") {
		t.Fatalf("anonymous filter = %s", got)
	}
	if contains(anonymous.FilterFields, "secret", false) {
		t.Fatalf("filter fields = %v, anonymous must not filter secret", anonymous.FilterFields)
	}

	admin, err := e.CompileList(posts, authn.Principal{ID: "01ADMIN", Role: "admin"})
	if err != nil {
		t.Fatalf("CompileList admin: %v", err)
	}
	if got := admin.Filter.String(); got != "true" {
		t.Fatalf("admin filter = %s, want true", got)
	}
	if admin.Hash == anonymous.Hash {
		t.Fatal("policy hash should differ between principals")
	}

	user := authn.Principal{ID: "01USER", Role: "user"}
	userPolicy, err := e.CompileList(posts, user)
	if err != nil {
		t.Fatalf("CompileList user: %v", err)
	}
	if !strings.Contains(userPolicy.Filter.String(), "published") {
		t.Fatalf("user filter = %s", userPolicy.Filter.String())
	}
	if contains(userPolicy.FilterFields, "secret", false) {
		t.Fatal("user should not be able to filter by secret")
	}
	if !contains(userPolicy.FilterFields, "title", false) {
		t.Fatal("user should be able to filter by title")
	}
	adminPolicy, err := e.CompileList(posts, authn.Principal{ID: "01ADMIN", Role: "admin"})
	if err != nil {
		t.Fatalf("CompileList admin: %v", err)
	}
	if !contains(adminPolicy.FilterFields, "secret", false) {
		t.Fatal("admin should be able to filter by secret")
	}
}

func TestFilterFieldsUnrestrictedWithoutColumnRules(t *testing.T) {
	t.Parallel()
	s, err := schema.Parse(strings.NewReader(`
version: 1
project: plain
tables:
  posts:
    fields:
      title: { type: text }
    permissions:
      list: "true"
`))
	if err != nil {
		t.Fatalf("schema.Parse: %v", err)
	}
	e, err := New(s)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	policy, err := e.CompileList(table(t, s, "posts"), authn.Principal{})
	if err != nil {
		t.Fatalf("CompileList: %v", err)
	}
	if policy.FilterFields != nil {
		t.Fatalf("filter fields = %v, want unrestricted", policy.FilterFields)
	}
}

func TestCompileListSupportsClaimsAndNow(t *testing.T) {
	t.Parallel()
	s, err := schema.Parse(strings.NewReader(`
version: 1
project: claims
tables:
  posts:
    fields:
      tenant_id: { type: text }
      title: { type: text }
    permissions:
      list: "resource.tenant_id == request.auth.claims.tenant && resource.title.startsWith('hello')"
      aggregate: "resource.tenant_id == request.auth.claims.tenant"
`))
	if err != nil {
		t.Fatalf("schema.Parse: %v", err)
	}
	e, err := New(s)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	posts := table(t, s, "posts")
	p := authn.Principal{ID: "01USER", Claims: map[string]any{"tenant": "acme"}}
	policy, err := e.CompileList(posts, p)
	if err != nil {
		t.Fatalf("CompileList: %v", err)
	}
	filter := policy.Filter.String()
	if !strings.Contains(filter, "tenant_id") || !strings.Contains(filter, "starts_with") {
		t.Fatalf("filter = %s", filter)
	}

	anon := authn.Principal{Claims: map[string]any{"tenant": "acme"}}
	if _, err := e.CompileList(posts, anon); err == nil {
		t.Fatal("anonymous claims rule should fail closed")
	}
}

func TestRowEvaluation(t *testing.T) {
	t.Parallel()
	e, s := testEngine(t)
	posts := table(t, s, "posts")

	cases := []struct {
		name      string
		action    schema.Action
		principal authn.Principal
		resource  map[string]any
		input     map[string]any
		want      bool
	}{
		{
			name: "public published", action: schema.ActionRead,
			resource: map[string]any{"published": true},
			want:     true,
		},
		{
			name: "private anonymous", action: schema.ActionRead,
			resource: map[string]any{"published": false, "author_id": "01A"},
			want:     false,
		},
		{
			name: "owner", action: schema.ActionRead,
			principal: authn.Principal{ID: "01A", Role: "user"},
			resource:  map[string]any{"published": false, "author_id": "01A"},
			want:      true,
		},
		{
			name: "other user", action: schema.ActionRead,
			principal: authn.Principal{ID: "01B", Role: "user"},
			resource:  map[string]any{"published": false, "author_id": "01A"},
			want:      false,
		},
		{
			name: "admin", action: schema.ActionRead,
			principal: authn.Principal{ID: "01C", Role: "admin"},
			resource:  map[string]any{"published": false, "author_id": "01A"},
			want:      true,
		},
		{
			name: "create anonymous", action: schema.ActionCreate,
			input: map[string]any{"title": "x"},
			want:  false,
		},
		{
			name: "create signed in", action: schema.ActionCreate,
			principal: authn.Principal{ID: "01A", Role: "user"},
			input:     map[string]any{"title": "x"},
			want:      true,
		},
		{
			name: "update owner", action: schema.ActionUpdate,
			principal: authn.Principal{ID: "01A", Role: "user"},
			resource:  map[string]any{"author_id": "01A"},
			input:     map[string]any{"title": "new"},
			want:      true,
		},
		{
			name: "delete user", action: schema.ActionDelete,
			principal: authn.Principal{ID: "01A", Role: "user"},
			resource:  map[string]any{"author_id": "01A"},
			want:      false,
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			got, err := e.Allow(tt.action, posts, tt.principal, tt.resource, tt.input)
			if err != nil {
				t.Fatalf("Allow: %v", err)
			}
			if got != tt.want {
				t.Fatalf("Allow = %v, want %v", got, tt.want)
			}
		})
	}

	locked := table(t, s, "locked")
	if got, err := e.Allow(schema.ActionRead, locked, authn.Principal{ID: "01A"}, map[string]any{}, nil); err != nil || got {
		t.Fatalf("missing rule = %v, %v; want deny", got, err)
	}
}

func TestFieldWriteAndProjection(t *testing.T) {
	t.Parallel()
	e, s := testEngine(t)
	posts := table(t, s, "posts")
	record := map[string]any{
		"id": "01POST", "title": "hello", "author_id": "01A",
		"tenant_id": "acme", "published": false, "secret": "hidden",
		"created_at": time.Now().UTC(), "updated_at": time.Now().UTC(), "version": int64(1),
	}

	user := authn.Principal{ID: "01A", Role: "user"}
	projected, err := e.Project(posts, user, record)
	if err != nil {
		t.Fatalf("Project: %v", err)
	}
	if _, ok := projected["secret"]; ok {
		t.Fatal("user received a hidden column")
	}
	if projected["title"] != "hello" || projected["id"] != "01POST" {
		t.Fatalf("projected = %v", projected)
	}

	admin := authn.Principal{ID: "01B", Role: "admin"}
	projected, err = e.Project(posts, admin, record)
	if err != nil {
		t.Fatalf("Project admin: %v", err)
	}
	if projected["secret"] != "hidden" {
		t.Fatal("admin did not receive the hidden column")
	}

	if err := e.AuthorizeWrite(schema.ActionUpdate, posts, user, record, map[string]any{"title": "new"}, record); err != nil {
		t.Fatalf("owner update: %v", err)
	}
	err = e.AuthorizeWrite(schema.ActionUpdate, posts, user, record, map[string]any{"secret": "leak"}, record)
	if err == nil || !strings.Contains(err.Error(), "forbidden") && !strings.Contains(err.Error(), "not allowed") && !strings.Contains(err.Error(), "not writable") {
		t.Fatalf("secret write error = %v", err)
	}
}

func TestCompileListMissingRuleDenies(t *testing.T) {
	t.Parallel()
	e, s := testEngine(t)
	locked := table(t, s, "locked")
	if _, err := e.CompileList(locked, authn.Principal{ID: "01A"}); !errors.Is(err, ErrDenied) {
		t.Fatalf("CompileList error = %v, want ErrDenied", err)
	}
	if _, err := e.CompileCount(locked, authn.Principal{ID: "01A"}); !errors.Is(err, ErrDenied) {
		t.Fatalf("CompileCount error = %v, want ErrDenied", err)
	}
	if _, err := e.CompileAggregate(locked, authn.Principal{ID: "01A"}); !errors.Is(err, ErrDenied) {
		t.Fatalf("CompileAggregate error = %v, want ErrDenied", err)
	}
}

func TestCountAndAggregateRequireOwnRules(t *testing.T) {
	t.Parallel()
	s, err := schema.Parse(strings.NewReader(`
version: 1
project: count
tables:
  posts:
    fields:
      title: { type: text }
    permissions:
      list: "true"
`))
	if err != nil {
		t.Fatalf("schema.Parse: %v", err)
	}
	e, err := New(s)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	posts := table(t, s, "posts")
	if _, err := e.CompileCount(posts, authn.Principal{}); !errors.Is(err, ErrDenied) {
		t.Fatalf("count without rule = %v", err)
	}
	if _, err := e.CompileAggregate(posts, authn.Principal{}); !errors.Is(err, ErrDenied) {
		t.Fatalf("aggregate without rule = %v", err)
	}
}

func TestUnsupportedRuleFailsStartup(t *testing.T) {
	t.Parallel()
	cases := []string{
		`list: "size(resource.title) > 1"`,
		`list: "resource.title.matches('x.*')"`,
		`list: "resource.title + 'x' == 'y'"`,
	}
	for _, permissions := range cases {
		yaml := `
version: 1
project: bad
tables:
  posts:
    fields:
      title: { type: text }
    permissions:
      ` + permissions + "\n"
		s, err := schema.Parse(strings.NewReader(yaml))
		if err != nil {
			t.Fatalf("schema.Parse: %v", err)
		}
		if _, err := New(s); err == nil {
			t.Fatalf("New accepted unsupported rule %q", permissions)
		}
	}
}

func TestPolicyHashChangesWithRule(t *testing.T) {
	t.Parallel()
	e, s := testEngine(t)
	posts := table(t, s, "posts")
	p := authn.Principal{ID: "01A", Role: "user"}
	first, err := e.CompileList(posts, p)
	if err != nil {
		t.Fatalf("CompileList: %v", err)
	}
	second, err := e.CompileCount(posts, p)
	if err != nil {
		t.Fatalf("CompileCount: %v", err)
	}
	if first.Hash == second.Hash {
		t.Fatal("list and count policies must not share a cursor hash")
	}
}

func TestCompiledPredicateRunsInSQLite(t *testing.T) {
	t.Parallel()
	e, s := testEngine(t)
	posts := table(t, s, "posts")
	policy, err := e.CompileList(posts, authn.Principal{ID: "01A", Role: "user"})
	if err != nil {
		t.Fatalf("CompileList: %v", err)
	}
	plan, err := queryv1.CompileList(posts, queryv1.ListOptions{
		Filter: policy.Filter,
		Sort:   []queryv1.Sort{{Field: "id"}},
		Limit:  10,
	})
	if err != nil {
		t.Fatalf("CompileList SQL: %v", err)
	}
	if !strings.Contains(plan.SQL, "WHERE") || !strings.Contains(plan.SQL, "published") {
		t.Fatalf("plan = %s", plan.SQL)
	}
}

func contains(values []string, target string, caseSensitive bool) bool {
	for _, value := range values {
		if caseSensitive && value == target {
			return true
		}
		if !caseSensitive && strings.EqualFold(value, target) {
			return true
		}
	}
	return false
}
