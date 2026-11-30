package policyv1

import (
	"errors"
	"strings"
	"testing"

	"github.com/doketfire/doketfire/internal/authn"
	"github.com/doketfire/doketfire/internal/schema"
)

func engineFromYAML(t *testing.T, yaml string) (*Engine, *schema.Schema) {
	t.Helper()
	s, err := schema.Parse(strings.NewReader(yaml))
	if err != nil {
		t.Fatalf("schema.Parse: %v", err)
	}
	e, err := New(s)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return e, s
}

func TestContextAuthValueVariants(t *testing.T) {
	t.Parallel()
	if got := requestContext(authn.Principal{})["auth"]; got != nil {
		t.Fatalf("anonymous auth = %#v, want nil", got)
	}

	value := authValue(authn.Principal{
		ID:     "01USER",
		Email:  "user@example.test",
		Role:   "user",
		KeyID:  "key-1",
		Scopes: []string{"read", "write"},
	})
	object, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("authValue = %T", value)
	}
	if object["id"] != "01USER" || object["email"] != "user@example.test" || object["role"] != "user" {
		t.Fatalf("auth object = %v", object)
	}
	if object["key_id"] != "key-1" {
		t.Fatalf("key_id = %#v", object["key_id"])
	}
	claims, ok := object["claims"].(map[string]any)
	if !ok || len(claims) != 0 {
		t.Fatalf("claims = %#v", object["claims"])
	}
	scopes, ok := object["scopes"].([]any)
	if !ok || len(scopes) != 2 || scopes[0] != "read" {
		t.Fatalf("scopes = %#v", object["scopes"])
	}

	withoutKey := authValue(authn.Principal{ID: "01USER"}).(map[string]any)
	if _, ok := withoutKey["key_id"]; ok {
		t.Fatal("missing key id should not be present")
	}
}

func TestEngineConstructionEdgeCases(t *testing.T) {
	t.Parallel()
	if _, err := New(nil); err == nil {
		t.Fatal("New accepted nil schema")
	}
	if _, err := New(&schema.Schema{}); err == nil {
		t.Fatal("New accepted invalid schema")
	}

	e, s := engineFromYAML(t, `
version: 1
project: empty-rules
tables:
  posts:
    fields:
      title: { type: text }
      secret:
        type: text
        permissions:
          read: ""
    permissions:
      list: ""
`)
	posts := table(t, s, "posts")
	if _, err := e.CompileList(posts, authn.Principal{ID: "01USER"}); !errors.Is(err, ErrDenied) {
		t.Fatalf("empty rule = %v, want ErrDenied", err)
	}
	projected, err := e.Project(posts, authn.Principal{ID: "01USER"}, map[string]any{"secret": "visible"})
	if err != nil {
		t.Fatalf("Project: %v", err)
	}
	if projected["secret"] != "visible" {
		t.Fatalf("empty field rule masked the column: %v", projected)
	}

	badCases := []string{
		`
version: 1
project: bad-rules
tables:
  posts:
    fields:
      title: { type: text }
    permissions:
      list: "1"
`,
		`
version: 1
project: bad-rules
tables:
  posts:
    fields:
      title:
        type: text
        permissions:
          read: "size(resource.title) > 1"
    permissions:
      list: "true"
`,
	}
	for _, yaml := range badCases {
		s, err := schema.Parse(strings.NewReader(yaml))
		if err != nil {
			t.Fatalf("schema.Parse: %v", err)
		}
		if _, err := New(s); err == nil {
			t.Fatalf("New accepted rule: %s", yaml)
		}
	}
}

func TestCompileListPolicyEdgeCases(t *testing.T) {
	t.Parallel()
	e, _ := testEngine(t)
	if _, err := e.compileListPolicy(schema.ActionList, nil, authn.Principal{}); err == nil {
		t.Fatal("nil table accepted")
	}

	restricted, tables := engineFromYAML(t, `
version: 1
project: restricted-filter
tables:
  posts:
    fields:
      tenant_id: { type: text }
      secret:
        type: text
        permissions:
          read: "request.auth.claims.tenant == resource.tenant_id"
    permissions:
      list: "true"
`)
	if _, err := restricted.CompileList(table(t, tables, "posts"), authn.Principal{}); err == nil {
		t.Fatal("anonymous field rule should fail closed")
	}
}

func TestAllowAndCanReadEdgeCases(t *testing.T) {
	t.Parallel()
	e, s := engineFromYAML(t, `
version: 1
project: row-errors
tables:
  posts:
    fields:
      title: { type: text }
    permissions:
      read: "request.auth.claims.tenant == 'acme'"
`)
	posts := table(t, s, "posts")
	resource := map[string]any{"title": "hello"}

	if _, err := e.Allow(schema.ActionRead, nil, authn.Principal{}, resource, nil); err == nil {
		t.Fatal("Allow accepted nil table")
	}
	if _, err := e.Allow(schema.ActionRead, posts, authn.Principal{}, resource, nil); err == nil {
		t.Fatal("runtime policy error was swallowed")
	}
	if _, err := e.CanRead(posts, authn.Principal{}, resource); err == nil {
		t.Fatal("CanRead swallowed runtime error")
	}
	allowed, err := e.CanRead(posts, authn.Principal{ID: "01USER", Claims: map[string]any{"tenant": "acme"}}, resource)
	if err != nil || !allowed {
		t.Fatalf("CanRead = %v, %v", allowed, err)
	}

	ast, issues := e.env.Compile("1")
	if issues != nil && issues.Err() != nil {
		t.Fatalf("compile probe: %v", issues.Err())
	}
	program, err := e.env.Program(ast)
	if err != nil {
		t.Fatalf("program probe: %v", err)
	}
	if _, err := e.eval(&compiledRule{source: "1", ast: ast, program: program}, authn.Principal{}, nil, nil); err == nil {
		t.Fatal("eval accepted non-boolean result")
	}
}

func TestAuthorizeWriteEdgeCases(t *testing.T) {
	t.Parallel()
	e, s := engineFromYAML(t, `
version: 1
project: writes
tables:
  posts:
    fields:
      title: { type: text }
      secret:
        type: text
        permissions:
          write: "request.auth.claims.tenant == 'acme'"
    permissions:
      create: "true"
      delete: "true"
  locked:
    fields:
      title: { type: text }
    permissions:
      create: "false"
`)
	posts := table(t, s, "posts")
	locked := table(t, s, "locked")
	record := map[string]any{"title": "hello"}

	allowed := authn.Principal{ID: "01USER", Claims: map[string]any{"tenant": "acme"}}
	if err := e.AuthorizeWrite(schema.ActionCreate, posts, allowed, nil, map[string]any{"title": "new", "secret": "s"}, record); err != nil {
		t.Fatalf("create with allowed field: %v", err)
	}
	denied := authn.Principal{ID: "01USER", Claims: map[string]any{"tenant": "other"}}
	if err := e.AuthorizeWrite(schema.ActionCreate, posts, denied, nil, map[string]any{"secret": "s"}, record); err == nil {
		t.Fatal("field write rule did not deny")
	}
	if err := e.AuthorizeWrite(schema.ActionCreate, posts, authn.Principal{}, nil, map[string]any{"secret": "s"}, record); err == nil {
		t.Fatal("field write runtime error was swallowed")
	}
	if err := e.AuthorizeWrite(schema.ActionCreate, locked, allowed, nil, map[string]any{"title": "x"}, record); err == nil {
		t.Fatal("collection write rule did not deny")
	}
	if err := e.AuthorizeWrite(schema.ActionDelete, posts, authn.Principal{}, record, nil, record); err != nil {
		t.Fatalf("delete should skip field rules: %v", err)
	}
}

func TestProjectEdgeCases(t *testing.T) {
	t.Parallel()
	e, s := engineFromYAML(t, `
version: 1
project: projection
tables:
  posts:
    fields:
      title: { type: text }
      secret:
        type: text
        permissions:
          read: "request.auth.claims.tenant == 'acme'"
    permissions:
      list: "true"
`)
	posts := table(t, s, "posts")
	record := map[string]any{
		"id": "01POST", "created_at": 1, "updated_at": 2, "version": int64(1),
		"title": "hello", "secret": "hidden",
	}

	if _, err := e.Project(nil, authn.Principal{}, record); err == nil {
		t.Fatal("Project accepted nil table")
	}
	for _, p := range []authn.Principal{
		{},
		{ID: "01USER", Claims: map[string]any{"tenant": "other"}},
	} {
		projected, err := e.Project(posts, p, record)
		if err != nil {
			t.Fatalf("Project: %v", err)
		}
		if _, ok := projected["secret"]; ok {
			t.Fatalf("hidden column leaked to %v", p)
		}
	}
	projected, err := e.Project(posts, authn.Principal{ID: "01USER", Claims: map[string]any{"tenant": "acme"}}, record)
	if err != nil {
		t.Fatalf("Project: %v", err)
	}
	if projected["secret"] != "hidden" || projected["id"] != "01POST" || projected["version"] != int64(1) {
		t.Fatalf("projected = %v", projected)
	}
}
