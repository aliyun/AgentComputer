// Package policy implements immutable, layered domain and TCP port policies.
package policy

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/netip"
	"strings"
)

const (
	MaxRules        = 256
	MaxPortsPerRule = 32
	MaxDenyPrefixes = 256
)

type rule struct {
	host     string
	wildcard bool
	ports    []int // nil means all TCP ports
}

// Policy has no exported mutable rule state. Its zero value denies everything.
// Parsed policies can be shared by concurrent connections.
type Policy struct {
	defaultAllow bool
	allow        []rule
	deny         []rule
	denyPrefixes []netip.Prefix
}

func Parse(data []byte) (*Policy, error) {
	obj, err := StrictObject(data, []string{"version", "defaultAction", "allow", "deny", "denyCidrs"})
	if err != nil {
		return nil, err
	}
	if _, err := integer(obj["version"], 1, 1); err != nil {
		return nil, errors.New("invalid policy version")
	}
	p := &Policy{}
	if raw, ok := obj["defaultAction"]; ok {
		action, err := stringValue(raw)
		if err != nil || (action != "allow" && action != "deny") {
			return nil, errors.New("invalid default action")
		}
		p.defaultAllow = action == "allow"
	}
	if raw, ok := obj["allow"]; ok {
		p.allow, err = parseRules(raw)
		if err != nil {
			return nil, err
		}
	}
	if raw, ok := obj["deny"]; ok {
		p.deny, err = parseRules(raw)
		if err != nil {
			return nil, err
		}
	}
	if len(p.allow)+len(p.deny) > MaxRules {
		return nil, errors.New("rule limit exceeded")
	}
	if raw, ok := obj["denyCidrs"]; ok {
		values, err := arrayValue(raw)
		if err != nil || len(values) > MaxDenyPrefixes {
			return nil, errors.New("invalid deny cidrs or limit exceeded")
		}
		for _, raw := range values {
			s, err := stringValue(raw)
			if err != nil {
				return nil, err
			}
			prefix, err := netip.ParsePrefix(s)
			// Mapped CIDRs have ambiguous lengths after unmapping. Require native
			// IPv4 CIDRs, matching the address checker's normalization instead.
			if err != nil || prefix.Addr().Is4In6() || prefix != prefix.Masked() || prefix.String() != s {
				return nil, errors.New("noncanonical deny cidr")
			}
			p.denyPrefixes = append(p.denyPrefixes, prefix)
		}
	}
	return p, nil
}

func parseRules(raw json.RawMessage) ([]rule, error) {
	values, err := arrayValue(raw)
	if err != nil || len(values) > MaxRules {
		return nil, errors.New("invalid rules or limit exceeded")
	}
	rules := make([]rule, 0, len(values))
	for _, value := range values {
		obj, err := StrictObject(value, []string{"host", "ports"})
		if err != nil {
			return nil, err
		}
		host, err := stringValue(obj["host"])
		if err != nil {
			return nil, err
		}
		r := rule{wildcard: strings.HasPrefix(host, "*.")}
		if r.wildcard {
			host = host[2:]
		}
		r.host, err = NormalizeHost(host)
		if err != nil {
			return nil, err
		}
		ports, ok := obj["ports"]
		if !ok {
			return nil, errors.New("missing rule ports")
		}
		if !bytes.Equal(ports, []byte("null")) {
			values, err := arrayValue(ports)
			if err != nil || len(values) == 0 || len(values) > MaxPortsPerRule {
				return nil, errors.New("invalid ports or limit exceeded")
			}
			seen := make(map[int]bool)
			for _, raw := range values {
				port, err := integer(raw, 1, 65535)
				if err != nil || seen[port] {
					return nil, errors.New("invalid or duplicate port")
				}
				seen[port] = true
				r.ports = append(r.ports, port)
			}
		}
		rules = append(rules, r)
	}
	return rules, nil
}

// DenyPrefixes returns a copy; callers cannot change the policy snapshot.
func (p *Policy) DenyPrefixes() []netip.Prefix {
	if p == nil {
		return nil
	}
	return append([]netip.Prefix(nil), p.denyPrefixes...)
}

// Evaluate requires a policy and fails closed for missing/nil layers or invalid
// targets. Each layer's deny wins over allow; layers are intersected, not merged.
func Evaluate(layers []*Policy, host string, port int) bool {
	host, err := NormalizeHost(host)
	if err != nil || port < 1 || port > 65535 || len(layers) == 0 {
		return false
	}
	for _, p := range layers {
		if p == nil || matches(p.deny, host, port) || (!matches(p.allow, host, port) && !p.defaultAllow) {
			return false
		}
	}
	return true
}

func matches(rules []rule, host string, port int) bool {
	for _, r := range rules {
		if (!r.wildcard && host != r.host) || (r.wildcard && !strings.HasSuffix(host, "."+r.host)) {
			continue
		}
		if r.ports == nil {
			return true
		}
		for _, allowed := range r.ports {
			if port == allowed {
				return true
			}
		}
	}
	return false
}
