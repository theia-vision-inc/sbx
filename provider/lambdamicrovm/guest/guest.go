// Package guest answers AWS Lambda MicroVM lifecycle hooks inside the sandbox, beside the guest agent: the image
// build's ready hook waits for the prepared stack, and the run hook delivers a launched MicroVM's launch config.
package guest

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/theia-vision-inc/sbx/agent"
)

const (
	hookPrefix = "/aws/lambda-microvms/runtime/v1/"
	maxBody    = 16 << 10
)

type runRequest struct {
	MicrovmID      string `json:"microvmId"`
	RunHookPayload string `json:"runHookPayload"`
}

type hooks struct {
	agent *agent.Agent
}

// Handler serves the run and ready hooks AWS calls on the agent's port, for the agent's Config.Hooks.
func Handler(a *agent.Agent) http.Handler {
	h := hooks{agent: a}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+hookPrefix+"ready", h.ready)
	mux.HandleFunc("POST "+hookPrefix+"run", h.run)
	return mux
}

func (h hooks) ready(w http.ResponseWriter, r *http.Request) {
	if !h.agent.Prepared() {
		slog.DebugContext(r.Context(), "Ready hook answered not yet prepared")
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	slog.InfoContext(r.Context(), "Ready hook answered prepared")
	w.WriteHeader(http.StatusOK)
}

func (h hooks) run(w http.ResponseWriter, r *http.Request) {
	var req runRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&req); err != nil || req.MicrovmID == "" {
		refuse(w, r, "The body must be JSON with a microvmId and a runHookPayload.")
		return
	}
	var launch agent.Launch
	if err := json.Unmarshal([]byte(req.RunHookPayload), &launch); err != nil {
		refuse(w, r, "The run hook payload is not a launch config.")
		return
	}
	launch.ID = req.MicrovmID
	switch err := h.agent.Deliver(launch); {
	case errors.Is(err, agent.ErrDelivered):
		slog.InfoContext(r.Context(), "Run hook repeated after the launch config was delivered", "microvm_id", launch.ID)
	case err != nil:
		refuse(w, r, err.Error())
		return
	default:
		slog.InfoContext(r.Context(), "Run hook delivered the launch config", "microvm_id", launch.ID)
	}
	w.WriteHeader(http.StatusOK)
}

func refuse(w http.ResponseWriter, r *http.Request, reason string) {
	slog.WarnContext(r.Context(), "Run hook refused", "reason", reason)
	w.WriteHeader(http.StatusBadRequest)
}
