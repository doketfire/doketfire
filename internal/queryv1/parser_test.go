package queryv1

import (
	"strings"
	"testing"
)

func TestParseFilterPrecedenceAndOperators(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input string
		want  string
	}{
		{`published = true && title ~ "go"`, `((published eq true) and (title like "go"))`},
		{`a = 1 || b = 2 && c = 3`, `((a eq 1) or ((b eq 2) and (c eq 3)))`},
		{`(a = 1 || b = 2) && c = 3`, `(((a eq 1) or (b eq 2)) and (c eq 3))`},
		{`not published = true`, `(not (published eq true))`},
		{`!published = true`, `(not (published eq true))`},
		{`score in [1, 2, 3]`, `(score in [1, 2, 3])`},
		{`tags contains "go"`, `(tags contains "go")`},
		{`title starts_with "Go"`, `(title starts_with "Go")`},
		{`deleted_at is_null`, `(deleted_at IS NULL)`},
		{`metadata.author = "Ada"`, `(metadata.author eq "Ada")`},
		{`title = 'it\'s'`, `(title eq "it's")`},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.input, func(t *testing.T) {
			t.Parallel()
			got, err := ParseFilter(tt.input)
			if err != nil {
				t.Fatalf("ParseFilter: %v", err)
			}
			if got.String() != tt.want {
				t.Fatalf("AST = %s, want %s", got.String(), tt.want)
			}
		})
	}
}

func TestParseFilterEmptyReturnsTrue(t *testing.T) {
	t.Parallel()
	got, err := ParseFilter("   ")
	if err != nil {
		t.Fatalf("ParseFilter: %v", err)
	}
	lit, ok := got.(*Literal)
	if !ok || lit.Value != true {
		t.Fatalf("empty filter = %#v, want true literal", got)
	}
}

func TestParseFilterErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input string
		want  string
	}{
		{`title =`, "expected a value"},
		{`title = 'unterminated`, "unterminated string"},
		{`a = 1 &&`, "expected a field path"},
		{`title in []`, "cannot be empty"},
		{`title in [1, 2`, "expected ',' or ']'"},
		{`title contains`, "expected a value"},
		{`title is_null extra`, "unexpected"},
		{`title = [1]`, "expected a value"},
		{`1 = 2`, "expected a field path"},
		{`title = 1 &`, "expected &&"},
		{`title = "x" garbage`, "unexpected"},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.input, func(t *testing.T) {
			t.Parallel()
			_, err := ParseFilter(tt.input)
			if err == nil {
				t.Fatalf("ParseFilter(%q) succeeded, want error", tt.input)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestParseFilterDepthAndConditionLimits(t *testing.T) {
	t.Parallel()

	deep := strings.Repeat("(", maxDepth+1) + "a = 1" + strings.Repeat(")", maxDepth+1)
	if _, err := ParseFilter(deep); err == nil {
		t.Fatal("deep filter succeeded")
	}

	parts := make([]string, maxConditions+1)
	for i := range parts {
		parts[i] = "a = 1"
	}
	if _, err := ParseFilter(strings.Join(parts, " && ")); err == nil {
		t.Fatal("too many conditions succeeded")
	}
}

func FuzzParseFilter(f *testing.F) {
	for _, seed := range []string{
		``,
		`published = true`,
		`published = true && title ~ "go"`,
		`a = 1 || b = 2 && c = 3`,
		`score in [1, 2, 3]`,
		`tags contains "go"`,
		`deleted_at is_null`,
		`title = 'unterminated`,
		`((((((((((a = 1))))))))))`,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, input string) {
		_, _ = ParseFilter(input)
	})
}
