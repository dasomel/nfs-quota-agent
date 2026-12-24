package main

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"

	"github.com/dasomel/nfs-quota-agent/internal/agent"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// signalRunner reports the first command and runs nothing.
type signalRunner chan string

func (r signalRunner) Run(name string, _ ...string) ([]byte, error) {
	select {
	case r <- name:
	default:
	}
	return nil, errors.New("no commands in this test")
}

// Serving the metrics endpoint starts the sampling, without which it has no
// usage to serve.
func TestStartMetricsSamplesUsage(t *testing.T) {
	ran := make(signalRunner, 1)
	defer quota.SetCommandRunnerForTesting(ran)()
	ag := agent.NewQuotaAgent(fake.NewSimpleClientset(), t.TempDir(), "/exports", "p")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if startMetrics(ctx, ag, "", "test") != nil {
		t.Error("sampling without a metrics endpoint")
	}
	stopped := startMetrics(ctx, ag, "127.0.0.1:0", "test")
	if stopped == nil {
		t.Fatal("no sampling with a metrics endpoint")
	}
	select {
	case <-ran:
	case <-time.After(10 * time.Second):
		t.Fatal("no collection")
	}
	cancel()
	<-stopped
}

// The test above is of startMetrics; this one is that run calls it.
func TestRunAgentStartsMetrics(t *testing.T) {
	parsed, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	for _, decl := range parsed.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "runAgent" {
			ast.Inspect(fn, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok && identName(call.Fun) == "startMetrics" {
					calls++
				}
				return true
			})
		}
	}
	if calls != 1 {
		t.Fatalf("runAgent calls startMetrics %d times, want 1", calls)
	}
}
