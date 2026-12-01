// Package guest answers AWS Lambda MicroVM lifecycle hooks inside the sandbox, beside the guest agent: the image
// build's ready hook waits for the prepared stack, and the run hook delivers a launched MicroVM's launch config.
package guest

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/theia-vision-inc/sbx/agent"
)

const (
	hookPrefix = "/aws/lambda-microvms/runtime/v1/"
	maxBody    = 16 << 10
	maxPayload = 4096
	// Lambda caps the run hook at 60 s; the hook answers before AWS gives up on it.
	runWait   = 59 * time.Second
	readyPoll = 100 * time.Millisecond
)

type runRequest struct {
	MicrovmID      string `json:"microvmId"`
	RunHookPayload string `json:"runHookPayload"`
}

type hooks struct {
	agent *agent.Agent
	mu    sync.Mutex
	id    string
}

// Handler serves the run and ready hooks AWS calls on the agent's port, for the agent's Config.Hooks.
func Handler(a *agent.Agent) http.Handler {
	h := &hooks{agent: a}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+hookPrefix+"ready", h.ready)
	mux.HandleFunc("POST "+hookPrefix+"run", h.run)
	return mux
}

func (h *hooks) ready(w http.ResponseWriter, r *http.Request) {
	if !h.agent.Prepared() {
		slog.DebugContext(r.Context(), "Ready hook answered not yet prepared")
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	slog.InfoContext(r.Context(), "Ready hook answered prepared")
	w.WriteHeader(http.StatusOK)
}

func (h *hooks) run(w http.ResponseWriter, r *http.Request) {
	var req runRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&req); err != nil || req.MicrovmID == "" || req.RunHookPayload == "" {
		refuse(w, r, http.StatusBadRequest, "The body must be JSON with a microvmId and a runHookPayload.")
		return
	}
	if len(req.RunHookPayload) > maxPayload {
		refuse(w, r, http.StatusBadRequest, "The run hook payload is past 4096 bytes.")
		return
	}
	var launch agent.Launch
	if err := json.Unmarshal([]byte(req.RunHookPayload), &launch); err != nil {
		refuse(w, r, http.StatusBadRequest, "The run hook payload is not a launch config.")
		return
	}
	launch.ID = req.MicrovmID
	if status, reason := h.deliver(launch); status != http.StatusOK {
		refuse(w, r, status, reason)
		return
	}
	deadline := time.NewTimer(runWait)
	defer deadline.Stop()
	poll := time.NewTicker(readyPoll)
	defer poll.Stop()
	for !h.agent.Ready() {
		select {
		case <-r.Context().Done():
			return
		case <-deadline.C:
			refuse(w, r, http.StatusServiceUnavailable, "The sandbox was not ready before the run hook's deadline.")
			return
		case <-poll.C:
		}
	}
	slog.InfoContext(r.Context(), "Run hook answered ready", "microvm_id", launch.ID)
	w.WriteHeader(http.StatusOK)
}

// deliver hands the agent the launch config once; a repeat for the same MicroVM is AWS retrying and waits again.
func (h *hooks) deliver(launch agent.Launch) (int, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch h.id {
	case launch.ID:
		return http.StatusOK, ""
	case "":
	default:
		return http.StatusConflict, "The sandbox already runs as another MicroVM."
	}
	if err := h.agent.Deliver(launch); errors.Is(err, agent.ErrDelivered) {
		return http.StatusConflict, "The sandbox already has its launch config."
	} else if err != nil {
		return http.StatusBadRequest, err.Error()
	}
	h.id = launch.ID
	slog.Info("Run hook delivered the launch config", "microvm_id", launch.ID)
	return http.StatusOK, ""
}

func refuse(w http.ResponseWriter, r *http.Request, status int, reason string) {
	slog.WarnContext(r.Context(), "Lifecycle hook refused", "path", r.URL.Path, "status", status, "reason", reason)
	w.WriteHeader(status)
}
