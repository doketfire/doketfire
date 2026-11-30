package policyv1

import "github.com/doketfire/doketfire/internal/authn"

// requestContext builds the CEL request object. Anonymous principals map to
// null so `request.auth != null` behaves as documented.
func requestContext(p authn.Principal) map[string]any {
	return map[string]any{"auth": authValue(p)}
}

func authValue(p authn.Principal) any {
	if p.ID == "" {
		return nil
	}
	scopes := make([]any, len(p.Scopes))
	for i, scope := range p.Scopes {
		scopes[i] = scope
	}
	claims := p.Claims
	if claims == nil {
		claims = map[string]any{}
	}
	value := map[string]any{
		"id":     p.ID,
		"email":  p.Email,
		"role":   p.Role,
		"scopes": scopes,
		"claims": claims,
	}
	if p.KeyID != "" {
		value["key_id"] = p.KeyID
	}
	return value
}
