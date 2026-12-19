package service

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	browserv1 "github.com/alcounit/browser-controller/apis/browser/v1"
	"github.com/alcounit/browser-service/pkg/event"
	"github.com/alcounit/selenosis/v2/pkg/auth"
)

func TestSetOwnerEnv(t *testing.T) {
	tests := []struct {
		name       string
		owner      string
		containers map[string]containerOption
		want       map[string]containerOption
	}{
		{name: "no auth, no containers"},
		{
			name:  "auth, no containers",
			owner: "bob",
			want:  map[string]containerOption{sidecarContainerName: {Env: map[string]string{auth.OwnerEnv: "bob"}}},
		},
		{
			name:  "client owner on sidecar replaced",
			owner: "bob",
			containers: map[string]containerOption{
				sidecarContainerName: {Env: map[string]string{auth.OwnerEnv: "mallory", "X": "1"}},
			},
			want: map[string]containerOption{
				sidecarContainerName: {Env: map[string]string{auth.OwnerEnv: "bob", "X": "1"}},
			},
		},
		{
			name:  "client owner on other container removed",
			owner: "bob",
			containers: map[string]containerOption{
				"browser": {Env: map[string]string{auth.OwnerEnv: "mallory", "A": "1"}},
			},
			want: map[string]containerOption{
				"browser":            {Env: map[string]string{"A": "1"}},
				sidecarContainerName: {Env: map[string]string{auth.OwnerEnv: "bob"}},
			},
		},
		{
			name: "no auth, client owner removed everywhere",
			containers: map[string]containerOption{
				"browser":            {Env: map[string]string{auth.OwnerEnv: "mallory", "A": "1"}},
				sidecarContainerName: {Env: map[string]string{auth.OwnerEnv: "mallory"}},
			},
			want: map[string]containerOption{
				"browser":            {Env: map[string]string{"A": "1"}},
				sidecarContainerName: {Env: map[string]string{}},
			},
		},
		{
			name:  "sidecar listed without env",
			owner: "bob",
			containers: map[string]containerOption{
				sidecarContainerName: {},
			},
			want: map[string]containerOption{
				sidecarContainerName: {Env: map[string]string{auth.OwnerEnv: "bob"}},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			if tt.owner != "" {
				ctx = auth.WithOwner(ctx, auth.Owner{Name: tt.owner})
			}
			opts := selenosisOptions{Containers: tt.containers}

			setOwnerEnv(ctx, &opts)

			if !maps.EqualFunc(opts.Containers, tt.want, func(a, b containerOption) bool {
				return maps.Equal(a.Env, b.Env)
			}) {
				t.Fatalf("containers = %v, want %v", opts.Containers, tt.want)
			}
		})
	}
}

func createdContainers(t *testing.T, fc *captureClient) map[string]containerOption {
	t.Helper()
	if fc.created == nil {
		t.Fatal("expected browser to be created")
	}
	raw := fc.created.ObjectMeta.Annotations[browserv1.SelenosisOptionsAnnotationKey]
	if raw == "" {
		return nil
	}
	var stored selenosisOptions
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		t.Fatalf("decode %s: %v", browserv1.SelenosisOptionsAnnotationKey, err)
	}
	return stored.Containers
}

func TestCreatePathsSetOwnerEnv(t *testing.T) {
	webdriver := func(t *testing.T, svc *Service, ctx context.Context) {
		setTestTransport(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
			return response(http.StatusOK, `{"value":{"sessionId":"orig"}}`), nil
		}))
		body, _ := json.Marshal(map[string]any{
			"capabilities": map[string]any{
				"alwaysMatch": map[string]any{
					"browserName":    "chrome",
					"browserVersion": "120",
					"selenosis:options": map[string]any{
						"containers": map[string]any{
							sidecarContainerName: map[string]any{"env": map[string]any{auth.OwnerEnv: "mallory"}},
							"browser":            map[string]any{"env": map[string]any{auth.OwnerEnv: "mallory", "A": "1"}},
						},
					},
				},
			},
		})
		req := newRequestWithParams(http.MethodPost, "/wd/hub/session", bytes.NewReader(body), nil).WithContext(ctx)
		svc.WebDriverNewSession(httptest.NewRecorder(), req)
	}
	playwright := func(t *testing.T, svc *Service, ctx context.Context) {
		query := "containers." + sidecarContainerName + ".env." + auth.OwnerEnv + "=mallory" +
			"&containers.browser.env." + auth.OwnerEnv + "=mallory&containers.browser.env.A=1"
		req := httptest.NewRequest(http.MethodGet, "/playwright/chromium/123?"+query, nil).WithContext(ctx)
		req = setParams(req, map[string]string{"name": "chromium", "version": "123"})
		svc.PlaywrightConnect(httptest.NewRecorder(), req)
	}

	for name, create := range map[string]func(*testing.T, *Service, context.Context){
		"webdriver":  webdriver,
		"playwright": playwright,
	} {
		for _, owner := range []string{"bob", ""} {
			t.Run(name+" owner="+owner, func(t *testing.T) {
				stream := newFakeStream()
				stream.events <- &event.BrowserEvent{Browser: runningBrowser("127.0.0.1")}
				fc := &captureClient{fakeClient: fakeClient{stream: stream}}
				svc := NewService(fc, ServiceConfig{Namespace: "ns", SidecarPort: "4444", BrowserStartTimeout: time.Second})

				ctx := context.Background()
				if owner != "" {
					ctx = auth.WithOwner(ctx, auth.Owner{Name: owner})
				}
				create(t, svc, ctx)

				containers := createdContainers(t, fc)
				got, ok := containers[sidecarContainerName].Env[auth.OwnerEnv]
				if owner == "" && ok {
					t.Fatalf("sidecar owner env without auth = %q, want none", got)
				}
				if owner != "" && got != owner {
					t.Fatalf("sidecar owner env = %q, want %q", got, owner)
				}
				browserEnv := containers["browser"].Env
				if _, ok := browserEnv[auth.OwnerEnv]; ok {
					t.Fatalf("owner env must not reach other containers: %v", browserEnv)
				}
				if browserEnv["A"] != "1" {
					t.Fatalf("client env must be kept: %v", browserEnv)
				}
			})
		}
	}
}
