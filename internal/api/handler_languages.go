package api

import (
	"net/http"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/audit"
	"agentcomputer/internal/executor"
)

func makeLanguagesHandler(detector *executor.LanguageDetector, mode string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeLanguages(w, r, detector.Inventory(), mode)
	}
}

func writeLanguages(w http.ResponseWriter, r *http.Request, inventory executor.LanguageInventory, mode string) {
	names := inventory.Names()
	w.Header().Set("Cache-Control", "no-store")
	audit.Outcome(r.Context(), audit.Success, "")
	audit.Update(r.Context(), func(e *audit.Event) { e.Details["count"] = len(names) })
	writeJSON(w, http.StatusOK, apitypes.LanguagesResponse{
		Languages: names, Mode: mode, Status: string(inventory.Status),
		LastDetected: inventory.LastDetected, FailedCommands: inventory.FailedCommands,
	})
}
