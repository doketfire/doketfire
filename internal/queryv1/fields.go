package queryv1

import (
	"fmt"
	"strings"
)

// ValidateFields rejects filter expressions that reference a top-level field
// outside allowed. A nil allowed list means unrestricted. Field-level policy
// uses this to prevent inference through filters and sorting.
func ValidateFields(e Expr, allowed []string) error {
	if allowed == nil || e == nil {
		return nil
	}
	set := make(map[string]struct{}, len(allowed))
	for _, name := range allowed {
		set[name] = struct{}{}
	}
	return walkFields(e, func(path string) error {
		name, _, _ := strings.Cut(path, ".")
		if _, ok := set[name]; !ok {
			return fmt.Errorf("query: field %q is not readable", name)
		}
		return nil
	})
}

func fieldAllowed(name string, allowed []string) bool {
	if allowed == nil {
		return true
	}
	for _, candidate := range allowed {
		if candidate == name {
			return true
		}
	}
	return false
}

func walkFields(e Expr, visit func(string) error) error {
	switch n := e.(type) {
	case *Field:
		return visit(n.Path)
	case *Binary:
		if err := walkFields(n.Left, visit); err != nil {
			return err
		}
		return walkFields(n.Right, visit)
	case *Unary:
		return walkFields(n.Expr, visit)
	case *List:
		for _, item := range n.Values {
			if err := walkFields(item, visit); err != nil {
				return err
			}
		}
	case *Literal, *Param:
		return nil
	default:
		return fmt.Errorf("query: unsupported expression %T", e)
	}
	return nil
}
