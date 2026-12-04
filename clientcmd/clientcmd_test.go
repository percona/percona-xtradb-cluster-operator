package clientcmd

import (
	"os"
	"path/filepath"
	"testing"
)

const testKubeconfig = `apiVersion: v1
kind: Config
clusters:
- name: test
  cluster:
    server: https://127.0.0.1:6443
contexts:
- name: test
  context:
    cluster: test
    user: test
current-context: test
users:
- name: test
  user:
    token: dummy
`

func setupKubeconfig(t *testing.T) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(path, []byte(testKubeconfig), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", path)
}

func TestNewClientQPSBurst(t *testing.T) {
	tests := map[string]struct {
		qps       string
		burst     string
		wantQPS   float32
		wantBurst int
		wantErr   bool
	}{
		"unset":          {},
		"both set":       {qps: "50", burst: "100", wantQPS: 50, wantBurst: 100},
		"fractional qps": {qps: "2.5", burst: "5", wantQPS: 2.5, wantBurst: 5},
		"only qps":       {qps: "20", wantQPS: 20},
		"only burst":     {burst: "40", wantBurst: 40},
		"qps garbage":    {qps: "abc", wantErr: true},
		"qps zero":       {qps: "0", wantErr: true},
		"qps negative":   {qps: "-1", wantErr: true},
		"burst garbage":  {burst: "abc", wantErr: true},
		"burst float":    {burst: "1.5", wantErr: true},
		"burst zero":     {burst: "0", wantErr: true},
		"burst negative": {burst: "-5", wantErr: true},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			setupKubeconfig(t)
			t.Setenv(envQPS, tt.qps)
			t.Setenv(envBurst, tt.burst)
			if tt.qps == "" {
				os.Unsetenv(envQPS)
			}
			if tt.burst == "" {
				os.Unsetenv(envBurst)
			}

			cl, err := NewClient()
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cl.restconfig.QPS != tt.wantQPS {
				t.Errorf("QPS = %v, want %v", cl.restconfig.QPS, tt.wantQPS)
			}
			if cl.restconfig.Burst != tt.wantBurst {
				t.Errorf("Burst = %v, want %v", cl.restconfig.Burst, tt.wantBurst)
			}
		})
	}
}
