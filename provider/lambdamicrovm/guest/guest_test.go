package guest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/theia-vision-inc/sbx/agent"
	"github.com/theia-vision-inc/sbx/provider/lambdamicrovm/guest"
	"github.com/theia-vision-inc/sbx/spec"
)

const hooks = "/aws/lambda-microvms/runtime/v1/"

type vm struct {
	base string
	dir  string
}

// prepare serves a prepared agent for a spec whose ready check passes once the file "up" exists.
func prepare(t *testing.T) *vm {
	t.Helper()
	s := &spec.Spec{
		Name:     "demo",
		Services: map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}},
		Ready:    []string{"test", "-f", "up"},
		Secrets:  []string{"API_KEY"},
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- agent.Serve(ctx, l, agent.Config{
			Spec: s, Prepare: true, Dir: dir, State: t.TempDir(),
			Log: slog.New(slog.DiscardHandler), Hooks: guest.Handler,
		})
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	return &vm{base: "http://" + l.Addr().String(), dir: dir}
}

func (v *vm) up(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(v.dir, "up"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

func (v *vm) post(t *testing.T, hook string, body any) int {
	t.Helper()
	raw, ok := body.([]byte)
	if !ok {
		var err error
		if raw, err = json.Marshal(body); err != nil {
			t.Fatal(err)
		}
	}
	resp, err := http.Post(v.base+hooks+hook, "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func runBody(id, payload string) map[string]string {
	return map[string]string{"microvmId": id, "runHookPayload": payload}
}

const payload = `{"id":"","domain":"sbx.example.com","agent_token":"","secrets":{"API_KEY":"k-1"},"env":{"STAGE":"dev"}}`

func exec(t *testing.T, v *vm, script string) string {
	t.Helper()
	var stdout bytes.Buffer
	code, err := agent.NewClient(v.base, nil).Exec(context.Background(), []string{"sh", "-c", script}, nil, &stdout, &stdout)
	if err != nil || code != 0 {
		t.Fatalf("Exec = %d, %v: %s", code, err, stdout.String())
	}
	return stdout.String()
}

//----//
// TESTS FOR Handler (the ready hook)
//----//

func TestReadyHookAnswersOnlyOncePrepared(t *testing.T) {
	v := prepare(t)
	if got := v.post(t, "ready", nil); got != http.StatusServiceUnavailable {
		t.Errorf("ready before the ready check passes = %d; want 503", got)
	}
	v.up(t)
	deadline := time.Now().Add(10 * time.Second)
	for v.post(t, "ready", nil) != http.StatusOK {
		if time.Now().After(deadline) {
			t.Fatal("the ready hook never answered 200")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

//----//
// TESTS FOR Handler (the run hook)
//----//

func TestRunHookDeliversThePayloadAsTheMicroVMAndAnswersOnceReady(t *testing.T) {
	v := prepare(t)
	v.up(t)
	started := time.Now()
	if got := v.post(t, "run", runBody("vm-123", payload)); got != http.StatusOK {
		t.Fatalf("run = %d; want 200", got)
	}
	if elapsed := time.Since(started); elapsed > 20*time.Second {
		t.Errorf("run answered after %s; want within 20 s", elapsed)
	}
	if ready, err := agent.NewClient(v.base, nil).Ready(context.Background()); err != nil || !ready {
		t.Errorf("Ready after the run hook = %v, %v; want true", ready, err)
	}
	if got := exec(t, v, `echo "$SBX_ID $SBX_DOMAIN $API_KEY $STAGE"`); got != "vm-123 sbx.example.com k-1 dev\n" {
		t.Errorf("exec env = %q; want the payload with the MicroVM's id", got)
	}
	if got := v.post(t, "run", runBody("vm-123", payload)); got != http.StatusOK {
		t.Errorf("a repeated run for the same MicroVM = %d; want 200", got)
	}
	if got := v.post(t, "run", runBody("vm-other", payload)); got != http.StatusConflict {
		t.Errorf("run for another MicroVM = %d; want 409", got)
	}
}

func TestRunHookRefusesABadRequest(t *testing.T) {
	v := prepare(t)
	cases := map[string]any{
		"not JSON":            []byte("{"),
		"no microvmId":        runBody("", payload),
		"no payload":          runBody("vm-1", ""),
		"payload not JSON":    runBody("vm-1", "{"),
		"payload over 4096 B": runBody("vm-1", `{"env":{"PAD":"`+strings.Repeat("x", 4096)+`"}}`),
		"wrong secrets":       runBody("vm-1", `{"secrets":{"OTHER":"x"}}`),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if got := v.post(t, "run", body); got != http.StatusBadRequest {
				t.Errorf("run = %d; want 400", got)
			}
		})
	}
	if got := v.post(t, "suspend", nil); got != http.StatusNotFound {
		t.Errorf("an unserved hook = %d; want 404", got)
	}
}
