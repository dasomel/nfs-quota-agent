package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/dasomel/nfs-quota-agent/internal/ui"
)

// runMainEnv makes the test binary behave as the real CLI, so fatal startup
// paths (os.Exit) can be observed from a child process.
const runMainEnv = "NFS_QUOTA_TEST_RUN_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(runMainEnv) == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestUIOptions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		unset   bool
		value   string
		want    string
		wantErr bool
	}{
		{name: "unset", unset: true, want: ""},
		{name: "set", value: "s3cret", want: "s3cret"},
		{name: "trailing newline", value: "  s3cret\n", want: "s3cret"},
		{name: "empty", value: "", wantErr: true},
		{name: "whitespace only", value: " \t\n", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Setenv first so the original value is restored after Unsetenv.
			t.Setenv("NFS_QUOTA_UI_AUTH_TOKEN", tc.value)
			if tc.unset {
				if err := os.Unsetenv("NFS_QUOTA_UI_AUTH_TOKEN"); err != nil {
					t.Fatal(err)
				}
			}
			got, err := uiOptions(ui.Options{Addr: ":1"})
			if (err != nil) != tc.wantErr {
				t.Fatalf("uiOptions() error = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr {
				if !strings.Contains(err.Error(), "NFS_QUOTA_UI_AUTH_TOKEN") {
					t.Errorf("error does not name the variable: %v", err)
				}
				return
			}
			if got.AuthToken != tc.want || got.Addr != ":1" {
				t.Errorf("uiOptions() = token %q addr %q, want %q %q", got.AuthToken, got.Addr, tc.want, ":1")
			}
		})
	}
}

// Every ui.Options literal in main.go must pass through uiOptions, otherwise
// that entry point serves without the token.
func TestEveryUIOptionsLiteralGoesThroughUIOptions(t *testing.T) {
	parsed, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	isOptions := func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return false
		}
		sel, ok := lit.Type.(*ast.SelectorExpr)
		return ok && sel.Sel.Name == "Options" && identName(sel.X) == "ui"
	}
	total, wrapped := 0, 0
	ast.Inspect(parsed, func(n ast.Node) bool {
		if isOptions(n) {
			total++
		}
		if call, ok := n.(*ast.CallExpr); ok && identName(call.Fun) == "uiOptions" && len(call.Args) == 1 && isOptions(call.Args[0]) {
			wrapped++
		}
		return true
	})
	if total != 2 || wrapped != total {
		t.Fatalf("ui.Options literals = %d, wrapped by uiOptions = %d, want 2 and 2", total, wrapped)
	}
}

func identName(e ast.Expr) string {
	if id, ok := e.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

func TestBlankUIAuthTokenIsFatal(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"ui", []string{"ui", "--addr=127.0.0.1:0"}},
		{"run with UI", []string{"run", "--enable-ui", "--ui-addr=127.0.0.1:0", "--kubeconfig=/nonexistent", "--metrics-addr="}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], tc.args...) // #nosec G204 G702 -- re-runs this test binary with fixed args
			cmd.Env = append(os.Environ(), runMainEnv+"=1", "NFS_QUOTA_UI_AUTH_TOKEN= \n")
			var out strings.Builder
			cmd.Stdout, cmd.Stderr = &out, &out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case err := <-done:
				if err == nil {
					t.Fatalf("exit status 0, want failure; output: %s", out.String())
				}
			case <-time.After(10 * time.Second):
				_ = cmd.Process.Kill()
				<-done
				t.Fatalf("process kept running with a blank token; output: %s", out.String())
			}
			if !strings.Contains(out.String(), "NFS_QUOTA_UI_AUTH_TOKEN") {
				t.Errorf("output does not name the variable: %s", out.String())
			}
		})
	}
}
