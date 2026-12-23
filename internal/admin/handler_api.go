package admin

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"agentcomputer/internal/audit"
	"agentcomputer/internal/docker"
	"agentcomputer/internal/hoststats"
	"agentcomputer/internal/settings"
	"agentcomputer/internal/version"

	"github.com/go-chi/chi/v5"
)

// HandleOverview answers the Overview page. It merges what used to be split
// between a JSON status endpoint and the dashboard template's data, so the page
// describes one consistent snapshot rather than stitching two together.
func (h *AdminHandler) HandleOverview(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	uptime := time.Since(h.startTime).Round(time.Second)
	cfg := h.effectiveConfig()

	out := OverviewDTO{
		Status:    "running",
		Uptime:    uptime.String(),
		Mode:      cfg.Mode,
		Transport: cfg.Transport,
		Version:   version.Version,
		Addr:      cfg.HTTP.Addr,
		Port:      cfg.HTTP.Port,
		Token:     cfg.Auth.Token,
	}
	if h.hostStats != nil {
		out.Host = new(hoststats.Snapshot)
		*out.Host = h.hostStats()
	}

	if _, runner := h.currentComputer(); runner != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if info, err := runner.EngineInfo(ctx); err == nil {
			out.Docker = info
		}
	}

	audit.Outcome(r.Context(), audit.Success, "")
	writeJSON(w, http.StatusOK, out)
}

func (h *AdminHandler) HandleListContainers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	_, runner := h.currentComputer()
	if runner == nil {
		audit.Outcome(r.Context(), audit.Success, "")
		writeJSON(w, http.StatusOK, []docker.ContainerInfo{})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	containers, err := runner.ListContainers(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if containers == nil {
		containers = []docker.ContainerInfo{}
	}

	audit.Outcome(r.Context(), audit.Success, "")
	writeJSON(w, http.StatusOK, containers)
}

func (h *AdminHandler) HandleStopContainer(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "missing container id")
		return
	}
	audit.Update(r.Context(), func(e *audit.Event) { e.Resource["container_id"] = id })

	done := h.busy.Begin()
	defer done()
	_, runner := h.currentComputer()
	if runner == nil {
		writeError(w, http.StatusServiceUnavailable, "no container runner available")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	if err := runner.StopContainer(ctx, id); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, docker.ErrContainerBusy) {
			status = http.StatusConflict
		}
		writeError(w, status, err.Error())
		return
	}

	audit.Outcome(r.Context(), audit.Success, "")
	w.WriteHeader(http.StatusNoContent)
}

func (h *AdminHandler) HandleGetLogs(w http.ResponseWriter, r *http.Request) {
	logType := r.URL.Query().Get("type")
	if logType == "" {
		logType = "service"
	}

	cfg := h.effectiveConfig()
	var logPath string
	switch logType {
	case "audit":
		logPath = cfg.AuditLogFile
	default:
		logPath = cfg.LogFile
	}

	if logPath == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"lines":  []string{"No log file configured for " + logType},
			"offset": 0,
		})
		return
	}

	file, err := os.Open(logPath)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"lines":  []string{"Cannot open log file: " + err.Error()},
			"offset": 0,
		})
		return
	}
	defer file.Close()

	info, _ := file.Stat()
	fileSize := info.Size()

	var seekPos int64
	offsetStr := r.URL.Query().Get("offset")
	if offsetStr != "" {
		fmt.Sscanf(offsetStr, "%d", &seekPos)
		if seekPos > fileSize {
			seekPos = fileSize
		}
	} else {
		seekPos = fileSize - 32*1024
		if seekPos < 0 {
			seekPos = 0
		}
	}

	file.Seek(seekPos, io.SeekStart)

	scanner := bufio.NewScanner(file)
	if seekPos > 0 && offsetStr == "" {
		scanner.Scan()
	}

	const maxLines = 500
	var lines []string
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	if lines == nil {
		lines = []string{}
	}

	if scanner.Err() != nil {
		audit.Outcome(r.Context(), audit.Failure, "io_error")
	} else {
		audit.Outcome(r.Context(), audit.Success, "")
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"lines":  lines,
		"offset": fileSize,
	})
}

func (h *AdminHandler) handleRestart(w http.ResponseWriter, r *http.Request) {
	var req settings.RestartRequest
	if !decodeSettingsBody(w, r, &req, false) {
		return
	}
	auditSettingsTarget(r, "restart", 0, req.Revision, "")
	if h.settings == nil {
		settingsProblem(w, r, http.StatusConflict, "restart_unmanaged", "Restart the service using your process manager or maintenance procedure.")
		return
	}
	op, err := h.settings.Restart(r.Context(), req)
	writeSettingsOperation(w, r, http.StatusAccepted, "restart", op, err)
}
