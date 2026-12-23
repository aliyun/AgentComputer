package audit

import "context"

// ExecutionInput records only source byte length when the original request
// carries references, including invalid references and resolution failures.
func ExecutionInput(ctx context.Context, text string, sensitive bool) {
	if !sensitive {
		Input(ctx, text)
		return
	}
	Update(ctx, func(e *Event) {
		n := len(text)
		e.InputBytes, e.InputSHA256, e.InputPreview = &n, "", ""
		e.Details["secret_sensitive"] = true
	})
}

// Secret records the committed object's transaction-captured identity only.
func Secret(ctx context.Context, id string, version int64) {
	Update(ctx, func(e *Event) {
		e.Resource["secret_id"] = id
		e.Details["secret_version"] = version
	})
}

// SecretReference contains only the snapshot identity, never a value or name.
type SecretReference struct {
	ID      string `json:"id"`
	Version int64  `json:"version"`
}

// SecretReferences annotates the resolver's deduplicated snapshot identities.
func SecretReferences(ctx context.Context, refs []SecretReference, count int) {
	Update(ctx, func(e *Event) {
		unique := make([]SecretReference, 0, len(refs))
		seen := make(map[SecretReference]bool, len(refs))
		for _, ref := range refs {
			if !seen[ref] {
				unique = append(unique, ref)
				seen[ref] = true
			}
		}
		e.Details["secret_ref_count"] = count
		e.Details["secret_refs"] = unique
	})
}

// SecretsHTTPPolicy identifies management routes without retaining names.
func SecretsHTTPPolicy(path, method, prefix string) (HTTPPolicy, bool) {
	collection := path == prefix
	item := len(path) > len(prefix)+1 && path[:len(prefix)+1] == prefix+"/"
	if !collection && !item {
		return HTTPPolicy{}, false
	}
	route := prefix
	if item {
		route += "/{name}"
	}
	action := "http.request_rejected"
	if collection {
		switch method {
		case "GET":
			action = "secret.list"
		case "POST":
			action = "secret.create"
		}
	} else {
		switch method {
		case "GET":
			action = "secret.get"
		case "PATCH":
			action = "secret.update"
		case "DELETE":
			action = "secret.delete"
		}
	}
	return HTTPPolicy{Action: action, Route: route}, true
}
