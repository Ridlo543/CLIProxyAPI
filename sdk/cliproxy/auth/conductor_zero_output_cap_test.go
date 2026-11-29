package auth

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type zeroOutputCapExecutor struct {
	identifier string
	succeedOn  int32
	calls      atomic.Int32
}

func (e *zeroOutputCapExecutor) Identifier() string { return e.identifier }

func (e *zeroOutputCapExecutor) Execute(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	n := e.calls.Add(1)
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	if e.succeedOn > 0 && n == e.succeedOn {
		return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
	}
	return cliproxyexecutor.Response{}, &Error{
		Code:       ErrorCodeTransientTransport,
		HTTPStatus: http.StatusBadGateway,
		Message:    "upstream stream closed with zero output",
	}
}

func (e *zeroOutputCapExecutor) ExecuteStream(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	n := e.calls.Add(1)
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	if e.succeedOn > 0 && n == e.succeedOn {
		ch <- cliproxyexecutor.StreamChunk{Payload: []byte(`data: {"ok":true}` + "\n\n")}
	} else {
		ch <- cliproxyexecutor.StreamChunk{Err: &Error{
			Code:       ErrorCodeTransientTransport,
			HTTPStatus: http.StatusBadGateway,
			Message:    "upstream stream closed with zero output",
		}}
	}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}

func (*zeroOutputCapExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (*zeroOutputCapExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (*zeroOutputCapExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestManagerZeroOutputRetriesOnceThenStops(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "execute"
		if stream {
			name = "stream"
		}
		t.Run(name+"/stops_after_2_attempts", func(t *testing.T) {
			provider := "zero-output-cap-" + name
			model := provider + "-model"
			manager := NewManager(nil, nil, nil)
			manager.SetRetryConfig(3, 0, 0)
			exec := &zeroOutputCapExecutor{identifier: provider}
			manager.RegisterExecutor(exec)
			registerRetryRoundLocalAuths(t, manager, provider, model, map[string]int{
				"auth-1": 1,
				"auth-2": 1,
				"auth-3": 1,
				"auth-4": 1,
				"auth-5": 1,
			})

			var err error
			if stream {
				_, err = manager.ExecuteStream(context.Background(), []string{provider}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
			} else {
				_, err = manager.Execute(context.Background(), []string{provider}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
			}
			if err == nil {
				t.Fatal("expected 502 error, got nil")
			}
			if got := statusCodeFromError(err); got != http.StatusBadGateway {
				t.Fatalf("status = %d, want 502 (err=%v)", got, err)
			}
			if got := exec.calls.Load(); got != 2 {
				t.Fatalf("attempts = %d, want 2 (1 retry then stop)", got)
			}
		})

		t.Run(name+"/recovers_on_second_attempt", func(t *testing.T) {
			provider := "zero-output-recover-" + name
			model := provider + "-model"
			manager := NewManager(nil, nil, nil)
			manager.SetRetryConfig(3, 0, 0)
			exec := &zeroOutputCapExecutor{identifier: provider, succeedOn: 2}
			manager.RegisterExecutor(exec)
			registerRetryRoundLocalAuths(t, manager, provider, model, map[string]int{
				"auth-1": 1,
				"auth-2": 1,
				"auth-3": 1,
			})

			if stream {
				res, err := manager.ExecuteStream(context.Background(), []string{provider}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
				if err != nil {
					t.Fatalf("ExecuteStream() error = %v", err)
				}
				for range res.Chunks {
				}
			} else {
				if _, err := manager.Execute(context.Background(), []string{provider}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{}); err != nil {
					t.Fatalf("Execute() error = %v", err)
				}
			}
			if got := exec.calls.Load(); got != 2 {
				t.Fatalf("attempts = %d, want 2", got)
			}
		})
	}
}
