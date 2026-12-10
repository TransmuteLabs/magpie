package extension

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/filelock"
	sdk "github.com/yetone/magpie/pkg/extension"
)

const trailingHostDeadline = 500 * time.Millisecond

type closedWorkerPipe struct{}

func (closedWorkerPipe) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }
func (closedWorkerPipe) Close() error              { return nil }

// awaitSignal reads one value that a parked fixture has to send.
func awaitSignal[T any](t *testing.T, signal <-chan T, what string) T {
	t.Helper()
	select {
	case value := <-signal:
		return value
	case <-time.After(15 * time.Second):
		t.Fatal(what)
	}
	return *new(T)
}

func TestWorkerResultRetiresOnlyAnUnacknowledgedStream(t *testing.T) {
	const service = `{"kind":"host.call","id":"host/%s","parent":"1","method":"state.get","params":{"key":%s}%s}` + "\n"
	const result = `{"kind":"result","id":"1","result":{}}` + "\n"
	for _, test := range []struct {
		name    string
		stream  string
		wantErr string
		// keys of the services the host begins, in their order
		served []string
		// ids of the services whose replies reach the worker
		replies []string
		// keys of the services that return once stopped
		stopped []string
		// keys that begin before any service is let go
		before []string
		// a service returns once stopped, as one that watches its own
		// context does; otherwise only once let go
		stoppable bool
	}{
		{
			name:    "result behind an unacknowledged event",
			stream:  `{"kind":"event","id":"1","seq":1,"event":"data","data":{}}` + "\n" + result,
			wantErr: "extension ended before its stream was acknowledged",
		},
		{
			// The Go runtime returns from a host service whose own deadline
			// passed while the host side is still running it.
			name:   "result beside an abandoned host service",
			stream: fmt.Sprintf(service, "1", `"trailing"`, "") + result,
			served: []string{"trailing"},
			before: []string{"trailing"},
		},
		{
			// The runtime then asks for the call's next service of that lane
			// and gives that one up too before its reply: it never starts.
			name:   "result beside an abandoned host service and its successor",
			stream: fmt.Sprintf(service, "1", `"trailing"`, "") + fmt.Sprintf(service, "2", `"next"`, "") + result,
			served: []string{"trailing"},
			before: []string{"trailing"},
		},
		{
			// A service whose own deadline passed while it waited for the one
			// before it is not started. The one behind it still is, and the
			// abandoned service's reply never reaches the worker.
			name: "a service given up while it waited is not started",
			stream: fmt.Sprintf(service, "1", `"trailing"`, "") + fmt.Sprintf(service, "2", `"late"`, `,"deadline":1`) +
				fmt.Sprintf(service, "3", `"next"`, ""),
			served:  []string{"trailing", "next"},
			replies: []string{"host/3"},
			before:  []string{"trailing"},
		},
		{
			// A service the runtime gave up is stopped once the call asks for
			// the lane again, so the next service does not wait for it.
			name:      "a superseded service is stopped for its successor",
			stream:    fmt.Sprintf(service, "1", `"trailing"`, "") + fmt.Sprintf(service, "2", `"next"`, ""),
			served:    []string{"trailing", "next"},
			replies:   []string{"host/2"},
			before:    []string{"trailing", "next"},
			stopped:   []string{"trailing"},
			stoppable: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			lifetime, cancel := context.WithCancel(t.Context())
			defer cancel()
			pending := &pendingCall{ctx: t.Context(), frames: make(chan sdk.Frame, 2)}
			blocked := make(chan struct{})
			var mutex sync.Mutex
			var keys, stopped, replies []string
			client := &workerClient{
				lifetime: lifetime, cancel: cancel, pending: map[string]*pendingCall{"1": pending},
				stdin: closedWorkerPipe{}, readDone: make(chan struct{}),
				writes: make(chan workerWrite),
				hostCall: func(ctx context.Context, _ sdk.Scope, _ string, raw json.RawMessage) (any, error) {
					var request sdk.StateGetRequest
					_ = json.Unmarshal(raw, &request)
					mutex.Lock()
					keys = append(keys, request.Key)
					mutex.Unlock()
					if test.stoppable {
						select {
						case <-blocked:
						case <-ctx.Done():
							mutex.Lock()
							stopped = append(stopped, request.Key)
							mutex.Unlock()
						}
					} else {
						<-blocked
					}
					return nil, nil
				},
			}
			// A live caller receives the replies that are still awaited.
			go func() {
				for work := range client.writes {
					mutex.Lock()
					replies = append(replies, work.frame.ID)
					mutex.Unlock()
					work.done <- nil
				}
			}()
			reader, writer := io.Pipe()
			defer reader.Close()
			defer writer.Close()
			client.stdout = reader
			go func() { _, _ = io.WriteString(writer, test.stream) }()
			go client.read()
			calls := strings.Count(test.stream, `"host.call"`)
			ends := strings.Contains(test.stream, result)
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				client.mu.Lock()
				arrived, ended := len(pending.hosts), pending.ended
				client.mu.Unlock()
				mutex.Lock()
				begun := slices.Equal(keys, test.before)
				mutex.Unlock()
				// Every service is dispatched and the row's keys began. With a
				// stoppable service the keys alone say so: the stopped service
				// is no longer counted among the dispatched ones.
				ready := arrived == calls && (!ends || ended)
				if !client.alive() || test.wantErr == "" && (ready || test.stoppable) && begun {
					break
				}
				time.Sleep(time.Millisecond)
			}
			if test.wantErr != "" {
				if client.alive() || client.err == nil || client.err.Error() != test.wantErr {
					t.Fatalf("protocol violation retired the worker with %v", client.err)
				}
				return
			}
			mutex.Lock()
			early := slices.Clone(keys)
			mutex.Unlock()
			if !slices.Equal(early, test.before) {
				t.Fatalf("services began %v before the rest was let go, want %v", early, test.before)
			}
			close(blocked)
			client.hostWG.Wait()
			pending.hostWG.Wait()
			close(client.writes)
			client.mu.Lock()
			ended, outstanding, running := pending.ended, len(pending.hosts), client.hostCounts[sdk.ProcessLaneCount]
			client.mu.Unlock()
			if !client.alive() || outstanding != 0 || running != 0 || ended != ends || ended && len(pending.frames) != 1 ||
				!slices.Equal(keys, test.served) || !slices.Equal(stopped, test.stopped) || !slices.Equal(replies, test.replies) {
				t.Fatalf("abandoned host services changed the reply: alive=%v ended=%v served=%v stopped=%v replies=%v outstanding=%d queued=%d err=%v",
					client.alive(), ended, keys, stopped, replies, outstanding, len(pending.frames), client.err)
			}
		})
	}
}

// parkStart is one host service of a parked execution that began on the host.
type parkStart struct {
	name string
	ctx  context.Context
}

type parkedReply struct {
	raw    json.RawMessage
	events []string
	err    error
}

type storeLock struct {
	file *os.File
	err  error
}

// parkedExecution is one fixture execution beside an open sibling stream.
// The private store lock holds the execution's host services until unlock.
type parkedExecution struct {
	manager        *Manager
	client         *workerClient
	scope          sdk.Scope
	sibling        sdk.Scope
	pid            int
	replies        chan parkedReply
	settled        chan error
	unlock         func()
	releaseSibling func()
}

// parkExecution starts the fixture execution of model beside an open sibling
// stream and returns once the execution's host services named by starts, as
// "method key", began on the host in that order.
func parkExecution(t *testing.T, model string, starts ...string) parkedExecution {
	t.Helper()
	manager, installed := fixtureManager(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	t.Cleanup(cancel)
	account, err := manager.Store().SaveAccount(Account{
		Plugin: installed.Manifest.ID, Provider: "provider", ID: "account", Auth: json.RawMessage(`{"token":"selected"}`),
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	scope := sdk.Scope{
		Plugin: account.Plugin, Provider: account.Provider, Account: account.ID, Generation: account.Generation, Attempt: 1,
	}
	var before struct {
		PID int `json:"pid"`
	}
	if err := json.Unmarshal(toolCall(t, manager, sdk.Scope{}, "pid", nil), &before); err != nil {
		t.Fatal(err)
	}
	lease, err := manager.Acquire(ctx, scope.Plugin)
	if err != nil {
		t.Fatal(err)
	}
	client := lease.client
	lease.Close()
	begun := make(chan parkStart, 8)
	hostCall := client.hostCall
	client.hostCall = func(ctx context.Context, scope sdk.Scope, method string, raw json.RawMessage) (any, error) {
		var request sdk.StateGetRequest
		_ = json.Unmarshal(raw, &request)
		begun <- parkStart{name: method + " " + request.Key, ctx: ctx}
		return hostCall(ctx, scope, method, raw)
	}
	parked, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseSibling := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseSibling)
	siblingScope := scope
	siblingScope.Operation = "abandoned-sibling"
	settled := make(chan error, 1)
	go func() {
		_, err := manager.Call(ctx, scope.Plugin, sdk.MethodProviderExecute, siblingScope,
			sdk.ExecuteRequest{Protocol: "chat", Model: "model"}, func(event Event) error {
				if event.Name == "accepted" {
					close(parked)
					<-release
				}
				return nil
			})
		settled <- err
	}()
	awaitSignal(t, parked, "the sibling stream never started")

	// The private store lock parks the host side of the execution's services.
	if err := manager.store.withPrivateStore(ctx, func(*os.Root) error { return nil }); err != nil {
		t.Fatal(err)
	}
	locked := make(chan storeLock, 1)
	execution := scope
	execution.Operation = "parked-execution"
	replies := make(chan parkedReply, 1)
	go func() {
		var out parkedReply
		out.raw, out.err = manager.Call(ctx, scope.Plugin, sdk.MethodProviderExecute, execution,
			sdk.ExecuteRequest{Protocol: "chat", Model: model}, func(event Event) error {
				out.events = append(out.events, event.Name)
				if event.Name == "data" {
					var current storeLock
					if current.file, current.err = os.OpenFile(
						filepath.Join(manager.store.root, "private", ".lock"), os.O_RDWR, 0); current.err == nil {
						var ok bool
						if ok, current.err = filelock.TryLock(current.file); !ok {
							current.file.Close()
							current.file = nil
							if current.err == nil {
								current.err = errors.New("the private store lock was busy")
							}
						}
					}
					locked <- current
				}
				return nil
			})
		replies <- out
	}()
	current := awaitSignal(t, locked, "the parked execution never reached its output")
	if current.err != nil {
		t.Fatal(current.err)
	}
	unlock := func() {
		filelock.Unlock(current.file)
		current.file.Close()
	}
	var unlockOnce sync.Once
	t.Cleanup(func() { unlockOnce.Do(unlock) })
	var first parkStart
	for _, start := range starts {
		timer := time.NewTimer(15 * time.Second)
		select {
		case begun := <-begun:
			timer.Stop()
			if begun.name != start {
				t.Fatalf("host service %q began before %q", begun.name, start)
			}
			if first.name == "" {
				first = begun
			} else if first.ctx.Err() == nil {
				// The service the runtime gave up is stopped once the call
				// asks for the lane again.
				t.Fatalf("host service %q was still running when %q began", first.name, begun.name)
			}
		case <-timer.C:
			client.mu.Lock()
			failure := client.err
			client.mu.Unlock()
			t.Fatalf("host service %q never began: %v", start, failure)
		}
	}
	return parkedExecution{manager: manager, client: client, scope: execution, sibling: siblingScope, pid: before.PID,
		replies: replies, settled: settled, unlock: func() { unlockOnce.Do(unlock) }, releaseSibling: releaseSibling}
}

// complete lets the parked services return and checks that both replies
// finished on the worker they started on.
func (parked parkedExecution) complete(t *testing.T) {
	t.Helper()
	parked.unlock()
	got := awaitSignal(t, parked.replies, "the parked execution never replied")
	if got.err != nil {
		t.Fatalf("reply lost beside its abandoned host service: %v", got.err)
	}
	var execution sdk.ExecuteResult
	if err := json.Unmarshal(got.raw, &execution); err != nil || execution.Outcome != "completed" ||
		!slices.Equal(got.events, []string{"accepted", "headers", "data"}) {
		t.Fatalf("reply = %s with events %v", got.raw, got.events)
	}
	parked.releaseSibling()
	if err := awaitSignal(t, parked.settled, "the sibling stream never finished"); err != nil {
		t.Fatalf("sibling stream lost beside an abandoned host service: %v", err)
	}
	for _, operation := range []string{parked.scope.Operation, parked.sibling.Operation} {
		journal, err := parked.manager.Store().Operation(parked.scope.Plugin, operation)
		if err != nil || journal.State != "completed" {
			t.Fatalf("operation %s journalled %+v: %v", operation, journal, err)
		}
	}
	var after struct {
		PID int `json:"pid"`
	}
	if err := json.Unmarshal(toolCall(t, parked.manager, sdk.Scope{}, "pid", nil), &after); err != nil || after.PID != parked.pid {
		t.Fatalf("an abandoned host service restarted the worker: %d -> %d (%v)", parked.pid, after.PID, err)
	}
}

// A handler may bound a trailing host service with its own deadline and
// return once the deadline passes. zcode and devin report their final
// diagnostic this way. The service then outlives the reply on the host side,
// and a slow host must not turn that reply and every sibling call into an
// uncertain operation.
func TestWorkerReplyOutlivesAbandonedHostCall(t *testing.T) {
	parked := parkExecution(t, "bounded-host-call", "state.get trailing")
	// The worker's own deadline starts before its host service frame does.
	time.Sleep(trailingHostDeadline + 300*time.Millisecond)
	parked.complete(t)
}

// The handler may then ask for the call's next service of the same lane, the
// way a diagnostic precedes a state write. While a slow host was still running
// the first, the second looked like a protocol violation and ended the worker
// with every call it had.
func TestWorkerServesHostServiceAfterAnAbandonedOne(t *testing.T) {
	parked := parkExecution(t, "chained-host-call", "state.get trailing", "state.get origins")
	parked.complete(t)
	kept, err := parked.manager.store.stateGetForInvocation(t.Context(), parked.scope, "origins")
	if err != nil || kept.Version != 1 || string(kept.Value) != `"recorded"` {
		t.Fatalf("the service behind an abandoned one did not run: %+v, %v", kept, err)
	}
}
