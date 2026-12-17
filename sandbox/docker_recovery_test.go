package sandbox

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

func TestDockerRecoveredWorkerStartsAfterProxyReconciliation(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	b := NewDockerBackend(DockerConfig{WorkspaceRoot: root, AuditRoot: root})
	labels := func(component string) map[string]string {
		// A worker created by this runner carries the policy mode; one without
		// it is replaced (see TestDockerReplacesWorkerCreatedWithAnotherPolicyMode).
		return map[string]string{
			LabelManagedBy: ManagedByRunner, LabelTask: "t1", LabelComponent: component,
			LabelLandlock: LandlockEnforce,
		}
	}
	var proxyStarted, workerStarted, oldProxyRemoved atomic.Bool
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /containers/json":
			_ = json.NewEncoder(w).Encode([]any{
				map[string]any{"Id": "old-proxy", "Labels": labels(ComponentProxy), "State": "exited"},
				map[string]any{"Id": "old-worker", "Labels": labels(ComponentWorker), "State": "exited"},
			})
		case "GET /networks/artex-task-t1":
			_ = json.NewEncoder(w).Encode(map[string]any{"Internal": true, "Driver": "bridge", "Options": fakeIsolatedBridgeOptions(), "Labels": labels(ComponentWorker)})
		case "GET /networks/egress-net":
			_, _ = w.Write([]byte("{}"))
		case "GET /networks":
			_, _ = w.Write([]byte(`[{"Name":"egress-net","Driver":"bridge","IPAM":{"Config":[{"Subnet":"172.18.0.0/16"}]}}]`))
		case "DELETE /containers/old-proxy":
			oldProxyRemoved.Store(true)
			w.WriteHeader(http.StatusNoContent)
		case "DELETE /containers/artex-egress-t1", "POST /networks/egress-net/connect":
			w.WriteHeader(http.StatusNoContent)
		case "POST /containers/create":
			if name := r.URL.Query().Get("name"); name != "artex-egress-t1" {
				t.Errorf("unexpected container creation: %s", name)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"Id": "new-proxy"})
		case "POST /containers/new-proxy/start":
			proxyStarted.Store(true)
			w.WriteHeader(http.StatusNoContent)
		case "GET /containers/old-worker/json":
			_, _ = w.Write([]byte(`{"HostConfig":{"ExtraHosts":[]}}`))
		case "POST /containers/old-worker/start":
			if !proxyStarted.Load() {
				t.Error("worker started before the proxy was reconciled")
			}
			workerStarted.Store(true)
			w.WriteHeader(http.StatusNoContent)
		case "POST /containers/old-worker/exec":
			if !workerStarted.Load() {
				http.Error(w, "worker is not running", http.StatusConflict)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"Id": "exec-1"})
		case "POST /exec/exec-1/start":
			w.WriteHeader(http.StatusOK)
		case "GET /exec/exec-1/json":
			_, _ = w.Write([]byte("{\"ExitCode\":0,\"Running\":false}"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fake.Close)
	transport := b.http.Transport.(*http.Transport)
	transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", fake.Listener.Addr().String())
	}
	t.Cleanup(transport.CloseIdleConnections)
	if n, err := b.Recover(ctx); err != nil || n != 1 {
		t.Fatalf("Recover = %d, %v, want 1 task", n, err)
	}
	// Recover does not know the proxy's scope or never-list: it removes it.
	if !oldProxyRemoved.Load() {
		t.Fatal("Recover kept the old proxy")
	}
	res, err := b.Exec(ctx, "t1", ExecRequest{Argv: []string{"true"}, TimeoutMS: 1000})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("Exec after recovery = %+v, %v", res, err)
	}
}

func TestResolveHostRootMatchesExactAndAncestorMounts(t *testing.T) {
	ctx := context.Background()
	hostname, err := os.Hostname()
	if err != nil || hostname == "" {
		t.Skip("hostname unavailable")
	}

	cases := []struct {
		name      string
		mounts    []mountPair
		wantWS    string
		wantAudit string
	}{
		{
			name: "parent named volume mount (arbitrary project name)",
			mounts: []mountPair{
				{Type: "volume", Destination: "/app/data", Source: "/var/lib/docker/volumes/artexx_data/_data"},
			},
			wantWS:    "/var/lib/docker/volumes/artexx_data/_data/tasks",
			wantAudit: "/var/lib/docker/volumes/artexx_data/_data/egress-audit",
		},
		{
			name: "exact bind mounts",
			mounts: []mountPair{
				{Type: "bind", Destination: "/app/data/tasks", Source: "/host/repo/data/tasks"},
				{Type: "bind", Destination: "/app/data/egress-audit", Source: "/host/repo/data/egress-audit"},
			},
			wantWS:    "/host/repo/data/tasks",
			wantAudit: "/host/repo/data/egress-audit",
		},
		{
			name: "exact mount wins over ancestor mount",
			mounts: []mountPair{
				{Type: "volume", Destination: "/app/data", Source: "/var/lib/docker/volumes/artex_data/_data"},
				{Type: "bind", Destination: "/app/data/tasks", Source: "/host/override/tasks"},
			},
			wantWS:    "/host/override/tasks",
			wantAudit: "/var/lib/docker/volumes/artex_data/_data/egress-audit",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := NewDockerBackend(DockerConfig{
				WorkspaceRoot:     "/app/data/tasks",
				HostWorkspaceRoot: "./data/tasks",
				AuditRoot:         "/app/data/egress-audit",
				HostAuditRoot:     "./data/egress-audit",
			})
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/containers/"+hostname+"/json" {
					_ = json.NewEncoder(w).Encode(map[string]any{"Mounts": tc.mounts})
					return
				}
				http.NotFound(w, r)
			}))
			t.Cleanup(fake.Close)
			transport := b.http.Transport.(*http.Transport)
			transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "tcp", fake.Listener.Addr().String())
			}
			t.Cleanup(transport.CloseIdleConnections)

			if got := b.resolveHostWorkspaceRoot(ctx); got != tc.wantWS {
				t.Errorf("resolveHostWorkspaceRoot = %q, want %q", got, tc.wantWS)
			}
			if got := b.resolveHostAuditRoot(ctx); got != tc.wantAudit {
				t.Errorf("resolveHostAuditRoot = %q, want %q", got, tc.wantAudit)
			}
		})
	}
}

func TestRecoverPrunesEmptyLegacyTaskNetwork(t *testing.T) {
	ctx := context.Background()
	b := NewDockerBackend(DockerConfig{WorkspaceRoot: t.TempDir(), AuditRoot: t.TempDir()})
	var deleted []string
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/containers/json":
			_, _ = w.Write([]byte("[]"))
		case r.Method == http.MethodGet && r.URL.Path == "/networks":
			_ = json.NewEncoder(w).Encode([]any{
				map[string]any{
					"Name": "artex-task-legacy", "Driver": "bridge", "Internal": true,
					"Labels":     map[string]string{LabelManagedBy: ManagedByRunner, LabelTask: "legacy"},
					"Options":    map[string]string{"com.docker.network.enable_ipv4": "true"},
					"Containers": map[string]any{},
				},
				map[string]any{
					"Name": "artex-task-busy", "Driver": "bridge", "Internal": true,
					"Labels":     map[string]string{LabelManagedBy: ManagedByRunner, LabelTask: "busy"},
					"Options":    map[string]string{"com.docker.network.enable_ipv4": "true"},
					"Containers": map[string]any{"cid-1": map[string]any{}},
				},
				map[string]any{
					"Name": "artex-task-iso", "Driver": "bridge", "Internal": true,
					"Labels":     map[string]string{LabelManagedBy: ManagedByRunner, LabelTask: "iso"},
					"Options":    fakeIsolatedBridgeOptions(),
					"Containers": map[string]any{},
				},
			})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/networks/"):
			deleted = append(deleted, strings.TrimPrefix(r.URL.Path, "/networks/"))
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fake.Close)
	transport := b.http.Transport.(*http.Transport)
	transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", fake.Listener.Addr().String())
	}
	t.Cleanup(transport.CloseIdleConnections)

	if _, err := b.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if len(deleted) != 1 || deleted[0] != "artex-task-legacy" {
		t.Fatalf("deleted networks = %v, want [artex-task-legacy]", deleted)
	}
}
