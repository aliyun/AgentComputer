// Package execution implements the explicit, one-shot execution API. It never
// invokes a legacy executor or falls back to an unconfined workload.
package execution

import (
	"encoding/json"
	"net/http"

	"github.com/aliyun/AgentComputer/confine/managed"
)

const (
	Backend        = "local-restricted"
	BodyLimit      = 512 * 1024
	SourceLimit    = 256 * 1024
	OutputLimit    = 1024 * 1024
	StartupSeconds = 15
	CleanupSeconds = 10
)

type Filesystem struct {
	ReadOnly  []string `json:"readOnly"`
	ReadWrite []string `json:"readWrite"`
	Hidden    []string `json:"hidden"`
}
type DomainRule struct {
	Host  string `json:"host"`
	Ports []int  `json:"ports"`
}
type Policy struct {
	Version       int          `json:"version"`
	DefaultAction string       `json:"defaultAction"`
	Allow         []DomainRule `json:"allow"`
	Deny          []DomainRule `json:"deny"`
	DenyCIDRs     []string     `json:"denyCidrs"`
}
type Network struct {
	Mode   string  `json:"mode"`
	Policy *Policy `json:"policy,omitempty"`
}
type Spec struct {
	Type       string     `json:"type"`
	Filesystem Filesystem `json:"filesystem"`
	Network    Network    `json:"network"`
}
type Request struct {
	Kind       string
	Source     string
	Language   string
	CWD        string
	Env        map[string]string
	Timeout    int
	Filesystem map[string][]string
	Network    *Network
}
type Resolved struct {
	Request
	EffectiveSpec    Spec
	DefaultsRevision string
	Argv             []string
	Extension        string
}
type Result struct {
	APIVersion        int     `json:"apiVersion"`
	ExecutionID       string  `json:"executionId"`
	Kind              string  `json:"kind"`
	Language          string  `json:"language,omitempty"`
	Backend           string  `json:"backend"`
	Status            string  `json:"status"`
	Started           *bool   `json:"started"`
	ExitCode          *int    `json:"exitCode"`
	TerminationReason string  `json:"terminationReason"`
	ErrorCode         *string `json:"errorCode"`
	CleanupComplete   bool    `json:"cleanupComplete"`
	Stdout            string  `json:"stdout"`
	Stderr            string  `json:"stderr"`
	StdoutTruncated   bool    `json:"stdoutTruncated"`
	StderrTruncated   bool    `json:"stderrTruncated"`
	OutputComplete    bool    `json:"outputComplete"`
	EffectiveSpec     Spec    `json:"effectiveSpec"`
	DefaultsRevision  string  `json:"defaultsRevision"`
	ExecutionTimeout  int     `json:"executionTimeout"`
}

func (r Result) OK() bool {
	return r.Status == "exited" && r.ExitCode != nil && *r.ExitCode == 0 && r.CleanupComplete
}
func boolPtr(v bool) *bool       { return &v }
func stringPtr(v string) *string { return &v }

type APIError struct {
	APIVersion       int    `json:"apiVersion"`
	Message          string `json:"error"`
	Code             string `json:"errorCode"`
	ExecutionStarted bool   `json:"executionStarted"`
	Field            string `json:"field,omitempty"`
	HTTPStatus       int    `json:"-"`
}

func (e *APIError) Error() string { return e.Code }
func reject(status int, code, field string) *APIError {
	message := "execution request was rejected"
	switch code {
	case "backend_disabled":
		message = "requested execution backend is disabled"
	case "backend_unavailable", "network_mode_unavailable":
		message = "requested execution backend is unavailable"
	case "cleanup_unresolved":
		message = "execution cleanup remains unresolved"
	case "execution_capacity_exceeded":
		message = "execution capacity is exhausted"
	case "unauthenticated":
		message = "authentication required"
	}
	return &APIError{APIVersion: 2, Message: message, Code: code, Field: field, HTTPStatus: status}
}
func WriteError(w http.ResponseWriter, e *APIError) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if e.HTTPStatus == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", "1")
	}
	w.WriteHeader(e.HTTPStatus)
	_ = json.NewEncoder(w).Encode(e)
}

// Only pure managed/policy types are imported; never the CLI or its runners.
type ownerSpec = managed.Spec
type workload = managed.Workload
type message = managed.Message
