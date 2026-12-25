package doctor

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// guarded lists, for every package through which a host or cluster could be
// changed, the identifiers doctor may use. Anything else needs a review: add
// only what reads. os/exec, io/ioutil and golang.org/x/sys are not importable.
// The guarantee covers this package and cmd/nfs-quota-agent/doctor.go only: a
// write inside a function doctor calls in another package is not seen here; the
// command allow-list and the unchanged-fixture test cover those only for
// commands run through the quota runner and writes inside the fixture.
var guarded = map[string]string{
	"os":      "Args Exit FileInfo Hostname IsNotExist ReadFile Stat Stderr Stdout",
	"io":      "Writer WriteString",
	"io/fs":   "ErrNotExist",
	"syscall": "Stat_t",

	"github.com/dasomel/nfs-quota-agent/internal/agent":   "ManagesPV",
	"github.com/dasomel/nfs-quota-agent/internal/cleanup": "DefaultProjectsFile DefaultProjidFile DefaultProvisionerName",
	"github.com/dasomel/nfs-quota-agent/internal/doctor":  "Env FileID Options Run WriteJSON WriteTable",
	"github.com/dasomel/nfs-quota-agent/internal/pvpath":  "Contains LocalPath NFSPath ToLocal",
	"github.com/dasomel/nfs-quota-agent/internal/quota": "CheckBtrfsQuotaAvailable CheckEnforcement CheckExt4QuotaAvailable " +
		"CheckXFSQuotaAvailable DetectFSTypeWithFindmnt ErrNotEnforced FSTypeBtrfs FSTypeExt4 FSTypeXFS " +
		"ForEachMappingLine LookPath WellFormedProjectFile",
	"github.com/dasomel/nfs-quota-agent/internal/status": "Sanitize WriteJSON",
}

// unguarded packages cannot change anything, or are covered by other tests:
// every Kubernetes API verb is recorded by the fake client.
var unguarded = []string{"context", "errors", "flag", "fmt", "maps", "path", "path/filepath", "slices", "strconv",
	"strings", "time", "k8s.io/api/core/v1", "k8s.io/apimachinery/pkg/apis/meta/v1", "k8s.io/client-go/kubernetes"}

func TestSourceUsesOnlyReadingCalls(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, "../../cmd/nfs-quota-agent/doctor.go")
	checked := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		checked++
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		imports := map[string]string{} // local name -> path
		for _, spec := range file.Imports {
			p, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			local := path.Base(p)
			if p == "k8s.io/api/core/v1" {
				local = "v1"
			}
			if spec.Name != nil {
				local = spec.Name.Name
			}
			if local == "." || local == "_" {
				t.Errorf("%s: import %q as %q", name, p, local)
			}
			if _, ok := guarded[p]; !ok && !slices.Contains(unguarded, p) {
				t.Errorf("%s: import %q is not on the list", name, p)
			}
			imports[local] = p
		}
		ast.Inspect(file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			x, ok := sel.X.(*ast.Ident)
			if !ok || x.Obj != nil { // a local variable shadows the package
				return true
			}
			if allowed, ok := guarded[imports[x.Name]]; ok && !slices.Contains(strings.Fields(allowed), sel.Sel.Name) {
				t.Errorf("%s: %s.%s is not on the list of reading identifiers", name, x.Name, sel.Sel.Name)
			}
			return true
		})
	}
	if checked < 10 {
		t.Error("too few files checked:", checked)
	}
}
