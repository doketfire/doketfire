package api

import "encoding/json"

// augmentOpenAPI adds the auth surface to the schema-generated document. It is
// intentionally tolerant: a caller-supplied OpenAPI document is never rejected
// because of documentation augmentation.
func augmentOpenAPI(doc []byte) []byte {
	var root map[string]any
	if err := json.Unmarshal(doc, &root); err != nil {
		return doc
	}
	paths, ok := root["paths"].(map[string]any)
	if !ok {
		paths = make(map[string]any)
		root["paths"] = paths
	}
	for path, ops := range authOpenAPIPaths() {
		if _, exists := paths[path]; !exists {
			paths[path] = ops
		}
	}
	for path, ops := range aggregateOpenAPIPaths() {
		if _, exists := paths[path]; !exists {
			paths[path] = ops
		}
	}
	for path, ops := range upsertOpenAPIPaths() {
		if _, exists := paths[path]; !exists {
			paths[path] = ops
		}
	}
	for path, ops := range realtimeOpenAPIPaths() {
		if _, exists := paths[path]; !exists {
			paths[path] = ops
		}
	}
	for path, ops := range systemOpenAPIPaths() {
		if _, exists := paths[path]; !exists {
			paths[path] = ops
		}
	}

	components, ok := root["components"].(map[string]any)
	if !ok {
		components = make(map[string]any)
		root["components"] = components
	}
	schemes, ok := components["securitySchemes"].(map[string]any)
	if !ok {
		schemes = make(map[string]any)
		components["securitySchemes"] = schemes
	}
	if _, exists := schemes["apiKeyAuth"]; !exists {
		schemes["apiKeyAuth"] = map[string]any{
			"type": "apiKey",
			"in":   "header",
			"name": "Authorization",
		}
	}

	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return doc
	}
	return append(out, '\n')
}

func authOpenAPIPaths() map[string]any {
	ok := map[string]any{"200": map[string]any{"description": "OK"}}
	created := map[string]any{"201": map[string]any{"description": "Created"}}
	noContent := map[string]any{"204": map[string]any{"description": "Revoked"}}
	secured := []map[string]any{{"bearerAuth": []any{}}, {"apiKeyAuth": []any{}}}

	return map[string]any{
		"/api/auth/register": map[string]any{
			"post": operation("register", "Register with email and password", []string{"auth"}, ok),
		},
		"/api/auth/login": map[string]any{
			"post": operation("login", "Login with email and password", []string{"auth"}, ok),
		},
		"/api/auth/refresh": map[string]any{
			"post": operation("refresh", "Rotate a refresh token", []string{"auth"}, ok),
		},
		"/api/auth/logout": map[string]any{
			"post": operation("logout", "Revoke a refresh token session (idempotent)", []string{"auth"}, ok),
		},
		"/api/auth/me": map[string]any{
			"get": securedOperation("me", "Current principal", []string{"auth"}, ok, secured),
		},
		"/api/auth/keys": map[string]any{
			"post": securedOperation("createApiKey", "Create an API key", []string{"auth"}, created, secured),
			"get":  securedOperation("listApiKeys", "List API keys", []string{"auth"}, ok, secured),
		},
		"/api/auth/keys/{id}": map[string]any{
			"delete": securedOperation("revokeApiKey", "Revoke an API key", []string{"auth"}, noContent, secured),
		},
		"/api/auth/email-change/request": map[string]any{
			"post": securedOperation("requestEmailChange", "Request an email change", []string{"auth"}, ok, secured),
		},
		"/api/auth/email-change/confirm": map[string]any{
			"post": operation("confirmEmailChange", "Confirm an email change", []string{"auth"}, ok),
		},
		"/api/auth/oauth/{provider}": map[string]any{
			"get": operation("startOAuth", "Start a GitHub or Google OAuth flow", []string{"auth"}, ok),
		},
		"/api/auth/oauth/{provider}/callback": map[string]any{
			"get": operation("completeOAuth", "Complete an OAuth flow", []string{"auth"}, ok),
		},
	}
}

func aggregateOpenAPIPaths() map[string]any {
	ok := map[string]any{"200": map[string]any{"description": "OK"}}
	secured := []map[string]any{{"bearerAuth": []any{}}, {"apiKeyAuth": []any{}}}
	return map[string]any{
		"/api/collections/{name}/records/count": map[string]any{
			"get": securedOperation("countRecords", "Count visible records", []string{"records"}, ok, secured),
		},
		"/api/collections/{name}/records/aggregate": map[string]any{
			"get": securedOperation("aggregateRecords", "Aggregate visible records", []string{"records"}, ok, secured),
		},
	}
}

func upsertOpenAPIPaths() map[string]any {
	responses := map[string]any{
		"200": map[string]any{"description": "Updated"},
		"201": map[string]any{"description": "Created"},
	}
	secured := []map[string]any{{"bearerAuth": []any{}}, {"apiKeyAuth": []any{}}}
	op := securedOperation("upsertRecord", "Create or update a record by id", []string{"records"}, responses, secured)
	op["parameters"] = []any{
		map[string]any{
			"name": "name", "in": "path", "required": true,
			"schema": map[string]any{"type": "string"},
		},
	}
	op["requestBody"] = map[string]any{
		"required": true,
		"content": map[string]any{
			"application/json": map[string]any{
				"schema": map[string]any{
					"type":                 "object",
					"additionalProperties": true,
					"description":          "Record data; a non-empty id selects the record to update or create.",
				},
			},
		},
	}
	return map[string]any{
		"/api/collections/{name}/records/upsert": map[string]any{
			"post": op,
		},
	}
}

func realtimeOpenAPIPaths() map[string]any {
	ok := map[string]any{"200": map[string]any{"description": "SSE stream started"}}
	noContent := map[string]any{"204": map[string]any{"description": "Subscriptions installed"}}
	secured := []map[string]any{{"bearerAuth": []any{}}, {"apiKeyAuth": []any{}}}
	return map[string]any{
		"/api/realtime": map[string]any{
			"get": map[string]any{
				"operationId": "realtimeStream",
				"summary":     "Open an SSE stream; resume with Last-Event-ID",
				"tags":        []string{"realtime"},
				"parameters": []any{map[string]any{
					"name": "Last-Event-ID", "in": "header", "required": false,
					"schema": map[string]any{"type": "string"},
				}},
				"responses": ok,
			},
		},
		"/api/realtime/subscriptions": map[string]any{
			"post": securedOperation("realtimeSubscribe", "Install realtime subscriptions", []string{"realtime"}, noContent, secured),
		},
	}
}

func systemOpenAPIPaths() map[string]any {
	ok := map[string]any{"200": map[string]any{"description": "OK"}}
	ready := map[string]any{
		"200": map[string]any{"description": "Ready"},
		"503": map[string]any{"description": "Database is not ready"},
	}
	secured := []map[string]any{{"bearerAuth": []any{}}, {"apiKeyAuth": []any{}}}
	return map[string]any{
		"/api/health": map[string]any{
			"get": operation("health", "Health check", []string{"system"}, ok),
		},
		"/api/ready": map[string]any{
			"get": operation("ready", "Readiness check (database ping)", []string{"system"}, ready),
		},
		"/metrics": map[string]any{
			"get": operation("metrics", "Prometheus metrics (text exposition format)", []string{"system"},
				map[string]any{
					"200": map[string]any{
						"description": "Metrics",
						"content": map[string]any{
							"text/plain": map[string]any{
								"schema": map[string]any{"type": "string"},
							},
						},
					},
				}),
		},
		"/api/collections": map[string]any{
			"get": securedOperation("listCollections", "List collections visible to the caller", []string{"collections"}, ok, secured),
		},
	}
}

func operation(id, summary string, tags []string, responses map[string]any) map[string]any {
	return map[string]any{
		"operationId": id,
		"summary":     summary,
		"tags":        tags,
		"responses":   responses,
	}
}

func securedOperation(id, summary string, tags []string, responses map[string]any, security []map[string]any) map[string]any {
	op := operation(id, summary, tags, responses)
	op["security"] = security
	return op
}
