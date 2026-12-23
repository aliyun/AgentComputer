package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"agentcomputer/internal/audit"
	"agentcomputer/internal/config"
	"agentcomputer/internal/inflight"
	"agentcomputer/internal/settings"
)

func TestAdminRestartRequiresSessionAndEffectiveOrigin(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Auth.AdminOrigin = "https://admin.example.test"
	h, _ := newAdminSettings(t, cfg, &blockingSettingsRuntime{})
	ctx := context.Background()
	saved := settings.Request{BaseRevision: 1, Scope: "system", Changes: map[string]json.RawMessage{"auth.admin_origin": json.RawMessage(`"https://next.example.test"`)}, Apply: true, IdempotencyKey: "authorize-origin"}
	plan, err := h.settings.Preview(ctx, saved)
	if err != nil {
		t.Fatal(err)
	}
	saved.Confirmation = plan.Confirmation
	op, err := h.settings.Save(ctx, saved)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(time.Second); ; {
		current, err := h.settings.Operation(ctx, op.ID)
		if err != nil {
			t.Fatal(err)
		}
		if current.Status == "pending_restart" && !current.Cancelable {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("cold settings were not authorized")
		}
		time.Sleep(time.Millisecond)
	}
	view, err := h.settings.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	router, output, cookie := auditedAdmin(t, h, "restart-secret")
	body, _ := json.Marshal(settings.RestartRequest{Revision: view.Revision, BootID: view.BootID, IdempotencyKey: "restart-key-never-log"})
	request := func(origin []string, session *http.Cookie, body string) {
		t.Helper()
		w := adminOriginRequest(router, http.MethodPost, "/admin/api/restart", body, origin, session, false, "https", "")
		switch {
		case session == nil:
			expectSettingsProblem(t, w, http.StatusUnauthorized, "unauthenticated")
		case len(origin) != 1 || origin[0] != cfg.Auth.AdminOrigin:
			expectSettingsProblem(t, w, http.StatusForbidden, "forbidden")
		default:
			expectSettingsProblem(t, w, http.StatusBadRequest, "invalid_argument")
		}
	}
	request([]string{cfg.Auth.AdminOrigin}, nil, string(body))
	for _, origin := range [][]string{nil, {"https://next.example.test"}, {"http://backend.internal:8080"}, {cfg.Auth.AdminOrigin, cfg.Auth.AdminOrigin}} {
		request(origin, cookie, string(body))
	}
	request([]string{cfg.Auth.AdminOrigin}, cookie, "")
	w := adminOriginRequest(router, http.MethodPost, "/admin/api/restart", string(body), []string{cfg.Auth.AdminOrigin}, cookie, false, "https", "")
	expectSettingsProblem(t, w, http.StatusConflict, "restart_unmanaged")

	stop := make(chan struct{}, 1)
	h.settings.SetRestartHooks(settings.RestartHooks{
		Context: ctx, Maintenance: inflight.New().Maintenance(), DrainBudget: time.Second,
		Preflight: func(context.Context, *config.Config, *config.Config) settings.RestartCheck { return "" },
		Drain:     func(context.Context) (func(), error) { return func() {}, nil },
		Stop:      func() error { stop <- struct{}{}; return nil },
	})
	output.Reset()
	w = adminOriginRequest(router, http.MethodPost, "/admin/api/restart", string(body), []string{cfg.Auth.AdminOrigin}, cookie, false, "https", "")
	accepted := settingsResponse[settings.Operation](t, w, http.StatusAccepted)
	if accepted.Restart == nil || accepted.Restart.BootID != view.BootID || !accepted.Restart.AdminOriginChanged || accepted.Restart.ListenerChanged || accepted.TargetRevision != view.Revision {
		t.Fatalf("unexpected restart response: %+v", accepted)
	}
	events := readAdminEvents(t, output)
	if len(events) != 1 || events[0].Action != "admin.server.restart" || events[0].Outcome != audit.Accepted || events[0].HTTPStatus != http.StatusAccepted || !strings.Contains(events[0].Resource["path"], accepted.ID) {
		t.Fatalf("restart audit did not record the accepted operation: %+v", events)
	}
	assertAdminSecretsAbsent(t, output.String(), "restart-key-never-log", "restart-secret", "https://next.example.test")
	select {
	case <-stop:
	case <-time.After(time.Second):
		t.Fatal("restart did not reach the fake graceful stop")
	}
	w = adminOriginRequest(router, http.MethodGet, settingsRoute+"/operations/"+accepted.ID, "", nil, cookie, false, "https", "")
	stored := settingsResponse[settings.Operation](t, w, http.StatusOK)
	if stored.Status != "restarting" || stored.Restart.ResultBootID != "" {
		t.Fatalf("old boot must not declare success: %+v", stored)
	}
}
