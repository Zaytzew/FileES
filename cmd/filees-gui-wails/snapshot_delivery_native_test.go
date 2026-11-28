//go:build windows

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/w32"
)

// Opt-in, in a separate test process: exercises native WebView2, all seven
// windows (including hidden receivers), large events and the shipping JS ACK
// receiver. No daemon connection, activation, user files or installed EXE.
// go test -c -tags production; FILEES_GUI_STORM_NATIVE_TEST=1 <test.exe>
//
//	-test.run=^TestStormSnapshotNativeWebViews$ -test.v -test.timeout=2m
func TestStormSnapshotNativeWebViews(t *testing.T) {
	if os.Getenv("FILEES_GUI_STORM_NATIVE_TEST") != "1" {
		t.Skip("opt-in native WebView2 fixture; run alone in a separate process")
	}
	if application.Get() != nil {
		t.Fatal("native fixture must run alone: another test already created the Wails application")
	}
	// testing runs tests in a new goroutine, not Wails' COM-initialised main
	// goroutine. Own one STA thread for the entire native message loop.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if hr := w32.CoInitializeEx(w32.COINIT_APARTMENTTHREADED); hr != 0 && hr != 1 {
		t.Fatalf("initialise fixture COM apartment: %#x", hr)
	}
	defer w32.CoUninitialize()
	ready := make(chan string, 16)
	acks := make(chan uint64, 16)
	failed := make(chan string, 16)
	host := application.New(application.Options{
		Name:    "FileES isolated storm fixture",
		Windows: application.WindowsOptions{DisableQuitOnLastWindowClosed: true},
		Assets: application.AssetOptions{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/snapshot-delivery.js" {
				data, err := frontend.ReadFile("frontend/snapshot-delivery.js")
				if err != nil {
					http.Error(w, err.Error(), 500)
					return
				}
				w.Header().Set("Content-Type", "text/javascript")
				_, _ = w.Write(data)
				return
			}
			w.Header().Set("Content-Type", "text/html")
			_, _ = fmt.Fprint(w, nativeStormPage)
		})},
	})
	s := newGUIService(nil)
	e := &nativeStormEmitter{}
	s.attachEmitter(e)
	aux := make(chan string, 16)
	host.Event.On("filees:test-aux-receipt", func(event *application.CustomEvent) {
		if id, ok := event.Data.(string); ok {
			aux <- id
		}
	})
	host.Event.On("filees:test-native-ready", func(event *application.CustomEvent) {
		if id, ok := event.Data.(string); ok {
			select {
			case ready <- id:
			default:
			}
		}
	})
	host.Event.On("filees:test-native-error", func(event *application.CustomEvent) {
		select {
		case failed <- fmt.Sprint(event.Data):
		default:
		}
	})
	host.Event.On("filees:test-native-ack", func(event *application.CustomEvent) {
		var revision uint64
		if text, ok := event.Data.(string); !ok || json.Unmarshal([]byte(text), &revision) != nil {
			select {
			case failed <- "invalid native ACK":
			default:
			}
			return
		}
		s.AcknowledgeSnapshot(revision)
		select {
		case acks <- revision:
		default:
		}
	})
	for i := 0; i < 7; i++ {
		window := host.Window.NewWithOptions(application.WebviewWindowOptions{
			Name: fmt.Sprintf("storm-fixture-%d", i), URL: fmt.Sprintf("/?window=%d", i),
			Hidden: true, Width: 640, Height: 480,
		})
		if i == 0 {
			e.manager = &dashboardEmitter{global: host.Event, dispatch: window.DispatchWailsEvent}
		}
	}
	result := make(chan error, 1)
	go func() {
		defer host.Quit()
		finish := func(err error) { result <- err }
		deadline := time.NewTimer(90 * time.Second)
		defer deadline.Stop()
		seen := map[string]bool{}
		for len(seen) < 7 {
			select {
			case id := <-ready:
				seen[id] = true
			case err := <-failed:
				finish(fmt.Errorf("WebView: %s", err))
				return
			case <-deadline.C:
				finish(fmt.Errorf("only %d/7 WebViews ready", len(seen)))
				return
			}
		}
		t.Log("seven native WebViews ready; no daemon or user data attached")
		// Force Wails' oversized event transport too, not only inline eval.
		s.mu.Lock()
		s.snapshot.ClientVersion = strings.Repeat("synthetic-fixture-", 16384)
		s.mu.Unlock()
		publish := func(revision uint64) {
			s.mu.Lock()
			s.snapshot.Revision = revision
			s.mu.Unlock()
			s.emitSnapshot()
		}
		for revision := uint64(1); revision <= 10000; revision++ {
			publish(revision)
		}
		// Keep updating for 45 s while the real renderer deliberately withholds
		// ACK. No timeout is allowed to release the native event slot.
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		hold := time.NewTimer(45 * time.Second)
		defer hold.Stop()
		latest := uint64(10000)
	blocked:
		for {
			select {
			case <-ticker.C:
				latest++
				publish(latest)
			case <-hold.C:
				break blocked
			case err := <-failed:
				finish(fmt.Errorf("WebView: %s", err))
				return
			case <-deadline.C:
				finish(fmt.Errorf("native fixture timeout"))
				return
			}
		}
		if calls := e.calls.Load(); calls != 1 {
			finish(fmt.Errorf("%d native events without ACK, want 1", calls))
			return
		}
		t.Logf("blocked renderer: %d updates, 1 native event; releasing ACK", latest)
		host.Event.Emit("filees:test-native-release")
		for {
			select {
			case revision := <-acks:
				if revision == latest {
					if calls := e.calls.Load(); calls != 2 {
						finish(fmt.Errorf("%d events after recovery, want initial + latest", calls))
						return
					}
					t.Logf("native JS rendered and acknowledged latest revision %d", latest)
					e.Emit(actionFeedbackEvent, "probe")
					seenAux := map[string]bool{}
					for len(seenAux) < 6 {
						select {
						case id := <-aux:
							seenAux[id] = true
						case err := <-failed:
							finish(fmt.Errorf("auxiliary WebView: %s", err))
							return
						case <-deadline.C:
							finish(fmt.Errorf("only %d/6 auxiliary feedback receipts", len(seenAux)))
							return
						}
					}
					t.Log("all six auxiliary WebViews received action feedback but no full snapshot")
					finish(nil)
					return
				}
			case err := <-failed:
				finish(fmt.Errorf("WebView: %s", err))
				return
			case <-deadline.C:
				finish(fmt.Errorf("native renderer did not resume"))
				return
			}
		}
	}()
	if err := host.Run(); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

type nativeStormEmitter struct {
	manager snapshotEmitter
	calls   atomic.Uint64
}

// Opt-in separate process. Real native hide/show and real browser receipts;
// only fixture snapshots, no daemon, installed profile, tray or repositories.
func TestDashboardVisibilityNative(t *testing.T) {
	profile := os.Getenv("FILEES_TEST_DASHBOARD_PROFILE")
	if profile == "" {
		t.Skip("standalone opt-in only")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if hr := w32.CoInitializeEx(w32.COINIT_APARTMENTTHREADED); hr != 0 && hr != 1 {
		t.Fatalf("COM: %x", hr)
	}
	defer w32.CoUninitialize()
	s := newGUIService(nil)
	host := application.New(application.Options{Name: "FileES synthetic cadence", Windows: application.WindowsOptions{DisableQuitOnLastWindowClosed: true, WebviewUserDataPath: profile}, Assets: application.AssetOptions{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!doctype html><script type="module">import {Events} from "/wails/runtime.js";Events.On("filees:snapshot",e=>Events.Emit("lab:receipt",JSON.stringify([e.data.revision,"clock_base" in e.data]))); await Events.Emit("lab:ready")</script>`)
	})}})
	ready := make(chan struct{}, 1)
	receipt := make(chan string, 32)
	host.Event.On("lab:ready", func(*application.CustomEvent) { ready <- struct{}{} })
	host.Event.On("lab:receipt", func(e *application.CustomEvent) { receipt <- fmt.Sprint(e.Data) })
	w := host.Window.NewWithOptions(application.WebviewWindowOptions{Name: "cadence", Title: "FileES isolated fixture", URL: "/", Hidden: true, Width: 64, Height: 64, InitialPosition: application.WindowXY, X: -20000, Y: -20000, Windows: application.WindowsWindow{HiddenOnTaskbar: true}})
	e := &nativeStormEmitter{manager: &dashboardEmitter{global: host.Event, dispatch: w.DispatchWailsEvent}}
	s.attachEmitter(e)
	s.trackDashboard(host, w)
	result := make(chan error, 1)
	go func() {
		defer host.Quit()
		result <- func() error {
			select {
			case <-ready:
			case <-time.After(12 * time.Second):
				return fmt.Errorf("no fixture page")
			}
			awaitHidden := func(want bool) error {
				until := time.Now().Add(4 * time.Second)
				for time.Now().Before(until) {
					s.presentationMu.Lock()
					hidden := s.cadence.hidden
					s.presentationMu.Unlock()
					if hidden == want {
						return nil
					}
					time.Sleep(10 * time.Millisecond)
				}
				return fmt.Errorf("missing native visibility: want hidden=%t visible=%t minimized=%t", want, w.IsVisible(), w.IsMinimised())
			}
			send := func(r uint64, stale bool) {
				s.mu.Lock()
				s.snapshot.Revision = r
				s.snapshot.Connected = true
				s.snapshot.Stale = stale
				s.mu.Unlock()
				s.emitSnapshot()
			}
			ack := func(r uint64) error {
				select {
				case got := <-receipt:
					if got != fmt.Sprintf("[%d,false]", r) {
						return fmt.Errorf("expected full %d got %s", r, got)
					}
					s.AcknowledgeClockView(r)
					return nil
				case <-time.After(3 * time.Second):
					return fmt.Errorf("no receipt %d", r)
				}
			}
			if err := awaitHidden(true); err != nil {
				return err
			}
			for i := uint64(1); i <= 2002; i++ {
				send(i, i%2 != 0)
			}
			if n := e.calls.Load(); n != 0 {
				return fmt.Errorf("hidden views dispatched: %d", n)
			}
			w.Show()
			if err := awaitHidden(false); err != nil {
				return err
			}
			if err := ack(2002); err != nil {
				return err
			}
			send(2003, false)
			if err := ack(2003); err != nil {
				return err
			}
			send(2004, false)
			send(2005, true)
			if err := ack(2005); err != nil {
				return err
			}
			w.Minimise()
			if err := awaitHidden(true); err != nil {
				return err
			}
			send(2006, false)
			send(2007, true)
			if n := e.calls.Load(); n != 3 {
				return fmt.Errorf("unexpected deliveries before restore: %d", n)
			}
			w.UnMinimise()
			if err := awaitHidden(false); err != nil {
				return err
			}
			if err := ack(2007); err != nil {
				return err
			}
			w.Hide()
			return awaitHidden(true)
		}()
	}()
	if err := host.Run(); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

func (e *nativeStormEmitter) Emit(name string, data ...any) bool {
	if name == snapshotEvent {
		e.calls.Add(1)
	}
	return e.manager.Emit(name, data...)
}

const nativeStormPage = `<!doctype html><meta charset="utf-8"><title>Isolated FileES storm fixture</title>
<p id="state">Waiting for a synthetic snapshot; no daemon connection.</p>
<script type="module">
import {Events} from "/wails/runtime.js";
import {createSnapshotReceiver} from "/snapshot-delivery.js";
const id = new URLSearchParams(location.search).get("window");
const report = error => Events.Emit("filees:test-native-error", String(error));
window.addEventListener("error", event => report(event.message));
if (id === "0") {
  let release;
  const blocked = new Promise(resolve => {release = resolve;});
  Events.On("filees:test-native-release", release);
  const receive = createSnapshotReceiver({
    render: snapshot => {document.querySelector("#state").textContent = "Revision " + snapshot.revision;},
    acknowledge: async revision => {await blocked; await Events.Emit("filees:test-native-ack", String(revision));},
    onError: report,
  });
  Events.On("filees:snapshot", event => receive(event.data));
} else {
  let copies = 0;
  Events.On("filees:snapshot", () => {copies++;});
  Events.On("filees:action-feedback", () => copies ? report("unwanted snapshot in window "+id) : Events.Emit("filees:test-aux-receipt", id));
}
await Events.Emit("filees:test-native-ready", id);
</script>`
