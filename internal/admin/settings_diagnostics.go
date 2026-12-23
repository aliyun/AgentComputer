package admin

import (
	"context"

	"agentcomputer/internal/config"
	"agentcomputer/internal/settings"
)

// ExecutionDiagnostics separates dependency discovery from verified isolation readiness.
type ExecutionDiagnostics struct {
	ModeSupport                 map[string]settings.ModeSupport `json:"mode_support"`
	HostIdentity                string                          `json:"host_identity,omitempty"`
	Interpreters                map[string]string               `json:"interpreters"`
	ConfineAvailable            bool                            `json:"confine_available"`
	BwrapAvailable              bool                            `json:"bwrap_available"`
	ComputerAvailable           *bool                           `json:"computer_available,omitempty"`
	ComputerExists              *bool                           `json:"computer_exists,omitempty"`
	ComputerUnavailableReason   string                          `json:"computer_unavailable_reason,omitempty"`
	RestrictedAvailable         *bool                           `json:"restricted_available,omitempty"`
	RestrictedUnavailableReason string                          `json:"restricted_unavailable_reason,omitempty"`
	LanguageInventory           *LanguageInventory              `json:"-"`
	*ExecutionSpecsDiagnostics
}

// ExecutionSpecsDiagnostics is omitted when no dispatcher is wired. Zero
// occupancy for a live dispatcher is an observation and is always serialized.
type ExecutionSpecsDiagnostics struct {
	Enabled           bool   `json:"execution_specs_enabled"`
	Available         bool   `json:"execution_specs_available"`
	Active            int    `json:"execution_specs_active"`
	Residue           int    `json:"execution_specs_residue"`
	Occupied          int    `json:"execution_specs_occupied"`
	Maximum           int    `json:"execution_specs_maximum"`
	FilteredPaths     int    `json:"execution_specs_filtered_paths"`
	UnavailableReason string `json:"execution_specs_unavailable_reason,omitempty"`
}

type LanguageInventory struct {
	Status    string   `json:"status"`
	Languages []string `json:"languages"`
}

type settingsViewDTO struct {
	settings.View
	Runtime           *ExecutionDiagnostics     `json:"runtime,omitempty"`
	ComputerTemplates []config.ComputerTemplate `json:"computer_templates"`
	LanguageInventory *LanguageInventory        `json:"language_inventory,omitempty"`
}

// SetExecutionDiagnostics supplies the live observations returned by GET
// /admin/api/settings. Like SetSettings, call it before serving requests.
func (h *AdminHandler) SetExecutionDiagnostics(provider func(context.Context) ExecutionDiagnostics) {
	h.executionDiagnostics = provider
}
