package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWithOwnerAndOwnerFrom(t *testing.T) {
	ctx := WithOwner(context.Background(), Owner{Name: "alice"})

	got, ok := OwnerFrom(ctx)
	if !ok {
		t.Fatal("expected owner to be present")
	}
	if got.Name != "alice" {
		t.Fatalf("unexpected owner name: %q", got.Name)
	}
}

func TestOwnerFromMissing(t *testing.T) {
	got, ok := OwnerFrom(context.Background())
	if ok {
		t.Fatal("expected owner to be absent")
	}
	if got != (Owner{}) {
		t.Fatalf("expected zero owner, got %+v", got)
	}
}

func TestWithOwnerOverridesPreviousValue(t *testing.T) {
	ctx := WithOwner(context.Background(), Owner{Name: "alice"})
	ctx = WithOwner(ctx, Owner{Name: "bob"})

	got, ok := OwnerFrom(ctx)
	if !ok {
		t.Fatal("expected owner to be present")
	}
	if got.Name != "bob" {
		t.Fatalf("expected latest owner, got %q", got.Name)
	}
}

func TestWithOwnerDoesNotAffectParentContext(t *testing.T) {
	parent := context.Background()
	child := WithOwner(parent, Owner{Name: "alice"})

	if _, ok := OwnerFrom(parent); ok {
		t.Fatal("expected parent context to be unchanged")
	}
	if _, ok := OwnerFrom(child); !ok {
		t.Fatal("expected child context to contain owner")
	}
}

func TestOwnerMiddleware(t *testing.T) {
	tests := []struct {
		name    string
		owner   string
		headers []string
		allowed bool
	}{
		{name: "no owner, no header", allowed: true},
		{name: "no owner, header", headers: []string{"bob"}, allowed: true},
		{name: "same owner", owner: "alice", headers: []string{"alice"}, allowed: true},
		{name: "other owner", owner: "alice", headers: []string{"bob"}},
		{name: "different case", owner: "alice", headers: []string{"Alice"}},
		{name: "missing header", owner: "alice"},
		{name: "empty header", owner: "alice", headers: []string{""}},
		{name: "other owner first", owner: "alice", headers: []string{"bob", "alice"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var nextCalls, rejectCalls int
			next := http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
				nextCalls++
				if values := req.Header.Values(OwnerHeader); len(values) != 0 {
					t.Errorf("owner header reached the handler: %v", values)
				}
				if req.Header.Get("X-Other") != "1" {
					t.Error("unrelated header must be kept")
				}
			})
			reject := func(rw http.ResponseWriter, _ *http.Request) {
				rejectCalls++
				rw.WriteHeader(http.StatusTeapot)
			}

			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("X-Other", "1")
			for _, h := range tt.headers {
				req.Header.Add(OwnerHeader, h)
			}
			rw := httptest.NewRecorder()
			OwnerMiddleware(tt.owner, reject)(next).ServeHTTP(rw, req)

			wantNext, wantReject, wantCode := 0, 1, http.StatusTeapot
			if tt.allowed {
				wantNext, wantReject, wantCode = 1, 0, http.StatusOK
			}
			if nextCalls != wantNext || rejectCalls != wantReject {
				t.Fatalf("next = %d, reject = %d, want %d and %d", nextCalls, rejectCalls, wantNext, wantReject)
			}
			if rw.Code != wantCode {
				t.Fatalf("status = %d, want %d", rw.Code, wantCode)
			}
		})
	}
}

func BenchmarkOwnerMiddleware(b *testing.B) {
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	reject := func(http.ResponseWriter, *http.Request) { b.Fatal("unexpected reject") }

	for _, bm := range []struct{ name, owner string }{{"no owner", ""}, {"same owner", "alice"}} {
		b.Run(bm.name, func(b *testing.B) {
			handler := OwnerMiddleware(bm.owner, reject)(next)
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			rw := httptest.NewRecorder()
			value := []string{"alice"}

			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				req.Header[OwnerHeader] = value
				handler.ServeHTTP(rw, req)
			}
		})
	}
}
