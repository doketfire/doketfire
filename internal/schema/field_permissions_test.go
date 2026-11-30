package schema

import (
	"strings"
	"testing"
)

func TestFieldPermissionsParseAndValidate(t *testing.T) {
	t.Parallel()
	src := `
version: 1
project: fields
tables:
  posts:
    fields:
      email:
        type: text
        permissions:
          read: "request.auth != null"
          write: "request.auth.role == 'admin'"
`
	s, err := Parse(strings.NewReader(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	f, ok := s.Tables[0].Field("email")
	if !ok {
		t.Fatal("missing field")
	}
	if f.Permissions["read"] != "request.auth != null" || f.Permissions["write"] != "request.auth.role == 'admin'" {
		t.Fatalf("permissions = %v", f.Permissions)
	}

	baseHash, err := Hash(s)
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	s.Tables[0].Fields[0].Permissions["read"] = "true"
	changedHash, err := Hash(s)
	if err != nil {
		t.Fatalf("Hash after change: %v", err)
	}
	if baseHash == changedHash {
		t.Fatal("field permission change did not affect schema hash")
	}

	s.Tables[0].Fields[0].Permissions["unknown"] = "true"
	if err := s.Validate(); err == nil || !strings.Contains(err.Error(), "invalid permission") {
		t.Fatalf("Validate error = %v, want invalid permission", err)
	}
}
