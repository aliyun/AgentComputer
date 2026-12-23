package secrets

import (
	"context"
	"sort"

	"agentcomputer/internal/audit"
	"agentcomputer/internal/execopts"
)

// Resolve validates before touching storage, snapshots the referenced records
// once, releases the SQL transaction, then decrypts and validates the final env.
// No reference means the old options path works even without a ready service.
func (s *Service) Resolve(ctx context.Context, options execopts.Options, kind execopts.Kind) (execopts.Options, error) {
	cloned, err := execopts.ValidateAndClone(options, kind)
	if err != nil {
		return execopts.Options{}, invalid()
	}
	if len(cloned.Secrets) == 0 {
		return cloned, nil
	}
	if s == nil || !s.IsReady() {
		return execopts.Options{}, unavailable()
	}
	unique := make(map[string]bool, len(cloned.Secrets))
	for _, name := range cloned.Secrets {
		unique[name] = true
	}
	names := make([]string, 0, len(unique))
	for name := range unique {
		names = append(names, name)
	}
	sort.Strings(names)
	records, err := s.snapshot(ctx, names, false)
	if err != nil {
		return execopts.Options{}, err
	}
	values := make(map[string]string, len(records))
	for _, r := range records {
		value, err := s.decrypt(r)
		if err != nil {
			return execopts.Options{}, err
		}
		values[r.info.Name] = value
	}
	if cloned.Env == nil {
		cloned.Env = make(map[string]string, len(cloned.Secrets))
	}
	for target, name := range cloned.Secrets {
		cloned.Env[target] = values[name]
	}
	cloned.Secrets = nil
	final, err := execopts.ValidateAndClone(cloned, kind)
	if err != nil {
		return execopts.Options{}, invalid()
	}
	refs := make([]audit.SecretReference, 0, len(records))
	for _, r := range records {
		refs = append(refs, audit.SecretReference{ID: r.info.ID, Version: r.info.Version})
	}
	audit.SecretReferences(ctx, refs, len(options.Secrets))
	return final, nil
}
