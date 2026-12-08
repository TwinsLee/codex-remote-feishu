package feishu

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/kxn/codex-remote-feishu/internal/core/control"
)

// Holding the controller lock while writing either response must not stall an
// unrelated gateway's reaction or let a reaction clear an earlier delivery error.
func TestMultiGatewayControllerSlowWebPreviewDoesNotBlockReaction(t *testing.T) {
	for _, download := range []bool{false, true} {
		t.Run(fmt.Sprintf("download=%t", download), func(t *testing.T) {
			c := NewMultiGatewayController()
			runtime := newFakeGatewayRuntime("reaction")
			worker := &gatewayWorker{
				config:  GatewayAppConfig{GatewayID: "reaction", AppID: "cli_reaction"},
				runtime: runtime, generation: 7,
				transportState: GatewayStateConnected, deliveryError: "earlier card failed",
				deliverySequence: 3, deliveryResultSequence: 3,
			}
			projectGatewayHealth(worker)
			c.workers["reaction"] = worker
			c.workers["preview"] = &gatewayWorker{previewer: &controllerHTTPPreviewer{serve: func(w http.ResponseWriter, _ *http.Request, _, _ string, gotDownload bool) bool {
				writeControllerPreviewResponse(w, "preview", gotDownload)
				return true
			}}}
			started, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			releaseResponse := func() { releaseOnce.Do(func() { close(release) }) }
			writer := &controllerBlockingPreviewWriter{ResponseRecorder: httptest.NewRecorder(), started: started, release: release}
			served := make(chan struct{})
			var handled bool
			go func() {
				handled = c.ServeWebPreview(writer, httptest.NewRequest(http.MethodGet, "/preview", nil), "scope", "artifact", download)
				close(served)
			}()
			t.Cleanup(func() {
				releaseResponse()
				waitControllerPreviewSignal(t, served, "preview response cleanup")
			})
			waitControllerPreviewSignal(t, started, "preview response write")

			operations := []Operation{{GatewayID: "reaction", Kind: OperationAddReaction, MessageID: "om-thinking", EmojiType: "Typing"}}
			applied := make(chan struct{})
			var applyErr error
			go func() {
				applyErr = c.Apply(context.Background(), operations)
				close(applied)
			}()
			t.Cleanup(func() {
				releaseResponse()
				waitControllerPreviewSignal(t, applied, "reaction cleanup")
			})
			waitControllerPreviewSignal(t, applied, "other gateway reaction while preview response is blocked")
			if applyErr != nil {
				t.Fatal(applyErr)
			}
			calls := runtime.applyCallsSnapshot()
			if len(calls) != 1 || len(calls[0]) != 1 || calls[0][0].GatewayID != "reaction" || calls[0][0].Kind != OperationAddReaction || calls[0][0].MessageID != "om-thinking" || calls[0][0].EmojiType != "Typing" {
				t.Fatalf("reaction reached wrong target: %#v", calls)
			}
			c.mu.RLock()
			generation, sequence, resultSequence := worker.generation, worker.deliverySequence, worker.deliveryResultSequence
			state, lastError := worker.status.State, worker.status.LastError
			c.mu.RUnlock()
			if generation != 7 || sequence != 4 || resultSequence != 3 || state != GatewayStateDegraded || lastError != "earlier card failed" {
				t.Fatalf("reaction changed delivery health: generation=%d sequence=%d result=%d state=%s error=%q", generation, sequence, resultSequence, state, lastError)
			}
			releaseResponse()
			waitControllerPreviewSignal(t, served, "preview response completion")
			if !handled || writer.Body.String() != "preview" {
				t.Fatalf("preview response lost: handled=%t body=%q", handled, writer.Body.String())
			}
			assertControllerPreviewContentType(t, writer.ResponseRecorder, download)
		})
	}
}

// Retiring a worker must drain its admitted HTTP requests before publishing a
// replacement or removing its cache owner, without holding the controller lock.
func TestMultiGatewayControllerWebPreviewDrainsBeforeRemoveAndUpsert(t *testing.T) {
	for _, change := range []string{"remove", "upsert"} {
		for _, download := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/download=%t", change, download), func(t *testing.T) {
				oldPreviewer := &controllerHTTPPreviewer{serve: func(w http.ResponseWriter, _ *http.Request, scope, preview string, gotDownload bool) bool {
					writeControllerPreviewResponse(w, "old:"+scope+":"+preview, gotDownload)
					return true
				}}
				newPreviewer := &controllerHTTPPreviewer{serve: func(w http.ResponseWriter, _ *http.Request, scope, preview string, gotDownload bool) bool {
					writeControllerPreviewResponse(w, "new:"+scope+":"+preview, gotDownload)
					return true
				}}
				c := NewMultiGatewayController()
				runtimes := newFakeGatewayRuntimeRegistry()
				c.newGateway = func(cfg GatewayAppConfig) gatewayRuntime {
					runtime := newFakeGatewayRuntime(cfg.GatewayID)
					runtimes.set(cfg.GatewayID, runtime)
					return runtime
				}
				c.newPreviewer = func(_ gatewayRuntime, cfg GatewayAppConfig) gatewayPreviewRuntime {
					if cfg.GatewayID == "reaction" {
						return noopGatewayPreviewer{}
					}
					if cfg.AppID == "cli_new" {
						return newPreviewer
					}
					return oldPreviewer
				}
				ctx, cancel := context.WithCancel(context.Background())
				for _, id := range []string{"preview", "reaction"} {
					if err := c.UpsertApp(ctx, GatewayAppConfig{GatewayID: id, AppID: "cli_old", AppSecret: "fake", Enabled: true}); err != nil {
						cancel()
						t.Fatal(err)
					}
				}
				stopped := make(chan struct{})
				var startErr error
				go func() {
					startErr = c.Start(ctx, func(context.Context, control.Action) *ActionResult { return nil })
					close(stopped)
				}()
				t.Cleanup(func() {
					cancel()
					waitControllerPreviewSignal(t, stopped, "controller stop")
					if startErr != nil {
						t.Error(startErr)
					}
				})
				for _, id := range []string{"preview", "reaction"} {
					waitFakeGatewayStarted(t, runtimes.wait(t, id))
				}
				oldRuntime := runtimes.get(t, "preview")
				c.mu.RLock()
				oldWorker := c.workers["preview"]
				gate := oldWorker.actionGate
				c.mu.RUnlock()
				// Observe the real wait transition, rather than guessing whether the
				// mutation goroutine has been scheduled from a quiet time window.
				draining := make(chan struct{})
				gate.cond = sync.NewCond(&controllerPreviewDrainLocker{Locker: &gate.mu, started: draining})
				started, release := make(chan struct{}), make(chan struct{})
				var releaseOnce sync.Once
				releaseResponse := func() { releaseOnce.Do(func() { close(release) }) }
				response := &controllerBlockingPreviewWriter{ResponseRecorder: httptest.NewRecorder(), started: started, release: release}
				served := make(chan struct{})
				var handled bool
				go func() {
					handled = c.ServeWebPreview(response, httptest.NewRequest(http.MethodGet, "/preview", nil), "accepted-scope", "accepted-artifact", download)
					close(served)
				}()
				t.Cleanup(func() {
					releaseResponse()
					waitControllerPreviewSignal(t, served, "accepted preview cleanup")
				})
				waitControllerPreviewSignal(t, started, "accepted preview response write")

				changed := make(chan struct{})
				var changeErr error
				go func() {
					if change == "remove" {
						changeErr = c.RemoveApp(ctx, "preview")
					} else {
						changeErr = c.UpsertApp(ctx, GatewayAppConfig{GatewayID: "preview", AppID: "cli_new", AppSecret: "fake", Enabled: true})
					}
					close(changed)
				}()
				t.Cleanup(func() {
					releaseResponse()
					waitControllerPreviewSignal(t, changed, "preview lifecycle cleanup")
				})
				waitControllerPreviewSignal(t, oldRuntime.stoppedCh, "retired runtime cancellation")
				select {
				case <-draining:
				case <-changed:
					t.Fatalf("%s completed before accepted HTTP response", change)
				case <-time.After(3 * time.Second):
					t.Fatal("retired worker did not start draining HTTP response")
				}
				c.mu.RLock()
				current := c.workers["preview"]
				sameRegistration := current == oldWorker && current.runtime == oldRuntime && current.previewer == oldPreviewer && current.config.AppID == "cli_old"
				c.mu.RUnlock()
				if !sameRegistration {
					t.Fatal("preview registration changed before HTTP response finished")
				}
				progressed := make(chan struct{})
				var reactionErr error
				var statuses []GatewayStatus
				go func() {
					reactionErr = c.Apply(ctx, []Operation{{GatewayID: "reaction", Kind: OperationAddReaction, MessageID: "om-thinking", EmojiType: "Typing"}})
					statuses = c.Status()
					close(progressed)
				}()
				waitControllerPreviewSignal(t, progressed, "reaction and Status while preview is draining")
				if reactionErr != nil || len(statuses) != 2 {
					t.Fatalf("draining blocked controller progress: error=%v status=%#v", reactionErr, statuses)
				}
				retiring := httptest.NewRecorder()
				if c.ServeWebPreview(retiring, httptest.NewRequest(http.MethodGet, "/preview", nil), "fresh-scope", "fresh-artifact", download) || retiring.Body.Len() != 0 {
					t.Fatalf("retiring preview admitted a new request: %q", retiring.Body.String())
				}
				releaseResponse()
				waitControllerPreviewSignal(t, served, "accepted preview completion")
				waitControllerPreviewSignal(t, changed, "preview lifecycle completion")
				if changeErr != nil {
					t.Fatal(changeErr)
				}
				if !handled || response.Body.String() != "old:accepted-scope:accepted-artifact" {
					t.Fatalf("accepted preview changed target: handled=%t body=%q", handled, response.Body.String())
				}
				assertControllerPreviewContentType(t, response.ResponseRecorder, download)
				fresh := httptest.NewRecorder()
				gotHandled := c.ServeWebPreview(fresh, httptest.NewRequest(http.MethodGet, "/preview", nil), "fresh-scope", "fresh-artifact", download)
				if change == "remove" {
					if gotHandled || fresh.Body.Len() != 0 {
						t.Fatalf("removed preview still handled a request: %q", fresh.Body.String())
					}
				} else {
					waitFakeGatewayStarted(t, runtimes.get(t, "preview"))
					if !gotHandled || fresh.Body.String() != "new:fresh-scope:fresh-artifact" {
						t.Fatalf("new request did not use replacement: %q", fresh.Body.String())
					}
					assertControllerPreviewContentType(t, fresh, download)
				}
			})
		}
	}
}

func TestMultiGatewayControllerWebPreviewSkipsNilAndContinuesAfterMiss(t *testing.T) {
	for _, download := range []bool{false, true} {
		t.Run(fmt.Sprintf("download=%t", download), func(t *testing.T) {
			c := NewMultiGatewayController()
			c.workers["nil-worker"] = nil
			c.workers["nil-previewer"] = &gatewayWorker{}
			var attempts int
			previewer := &controllerHTTPPreviewer{serve: func(w http.ResponseWriter, _ *http.Request, scope, preview string, gotDownload bool) bool {
				attempts++
				if attempts == 1 || preview == "missing" {
					return false
				}
				writeControllerPreviewResponse(w, scope+":"+preview, gotDownload)
				return true
			}}
			for _, id := range []string{"first", "second"} {
				c.workers[id] = &gatewayWorker{previewer: previewer}
			}
			response := httptest.NewRecorder()
			if !c.ServeWebPreview(response, httptest.NewRequest(http.MethodGet, "/preview", nil), "scope", "artifact", download) || response.Body.String() != "scope:artifact" || attempts != 2 {
				t.Fatalf("miss did not continue: body=%q attempts=%d", response.Body.String(), attempts)
			}
			assertControllerPreviewContentType(t, response, download)
			missing := httptest.NewRecorder()
			if c.ServeWebPreview(missing, httptest.NewRequest(http.MethodGet, "/preview", nil), "scope", "missing", download) || missing.Body.Len() != 0 || attempts != 4 {
				t.Fatalf("missing preview was handled: body=%q attempts=%d", missing.Body.String(), attempts)
			}
		})
	}
}

type controllerHTTPPreviewer struct {
	noopGatewayPreviewer
	serve func(http.ResponseWriter, *http.Request, string, string, bool) bool
}

func (p *controllerHTTPPreviewer) ServeWebPreview(w http.ResponseWriter, r *http.Request, scope, preview string, download bool) bool {
	return p.serve(w, r, scope, preview, download)
}

// sync.Cond calls Unlock only when wait has entered the drain loop.
// The embedded locker is the gate's real mutex; no production hook is needed.
type controllerPreviewDrainLocker struct {
	sync.Locker
	started chan struct{}
	once    sync.Once
}

func (l *controllerPreviewDrainLocker) Unlock() {
	l.once.Do(func() { close(l.started) })
	l.Locker.Unlock()
}

type controllerBlockingPreviewWriter struct {
	*httptest.ResponseRecorder
	started chan struct{}
	release <-chan struct{}
	once    sync.Once
}

func (w *controllerBlockingPreviewWriter) Write(body []byte) (int, error) {
	w.once.Do(func() { close(w.started) })
	<-w.release
	return w.ResponseRecorder.Write(body)
}

func writeControllerPreviewResponse(w http.ResponseWriter, body string, download bool) {
	contentType := "text/html"
	if download {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

func assertControllerPreviewContentType(t *testing.T, response *httptest.ResponseRecorder, download bool) {
	t.Helper()
	want := "text/html"
	if download {
		want = "application/octet-stream"
	}
	if response.Code != http.StatusOK || response.Header().Get("Content-Type") != want {
		t.Fatalf("wrong preview response: code=%d content-type=%q", response.Code, response.Header().Get("Content-Type"))
	}
}

func waitControllerPreviewSignal(t *testing.T, signal <-chan struct{}, operation string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", operation)
	}
}
