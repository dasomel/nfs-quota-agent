package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/dasomel/nfs-quota-agent/internal/audit"
	"github.com/dasomel/nfs-quota-agent/internal/status"
)

// decodeStrict requires out to be exactly one document of T's fields.
func decodeStrict[T any](t *testing.T, out string) T {
	t.Helper()
	var doc T
	dec := json.NewDecoder(strings.NewReader(out))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("decode: %v\n%q", err, out)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		t.Fatalf("more than one document: %q", out)
	}
	// Round trip: nothing in the output is lost or added by the struct.
	again, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	var a, b any
	if json.Unmarshal([]byte(out), &a) != nil || json.Unmarshal(again, &b) != nil || !reflect.DeepEqual(a, b) {
		t.Errorf("round trip differs:\n%s\n%s", out, again)
	}
	return doc
}

func str(p *string) string {
	if p == nil {
		return "<null>"
	}
	return *p
}

func TestStatusJSON(t *testing.T) {
	base := statusFixture(t, fakeBtrfs{})
	useStatusClient(t, fake.NewSimpleClientset(
		nfsPV("pv-full", "/data/pvc-full", "applied"), nfsPV("pv-broken", "/data/gone", "failed")))
	out := capture(t, &os.Stdout, func() { runStatus([]string{"--path", base, "--format=json"}) })
	doc := decodeStrict[status.StatusDocument](t, out)

	if doc.Path != base || doc.Filesystem != "btrfs" || doc.Timestamp.IsZero() || doc.Disk.Total == 0 ||
		!doc.PVStatusAvailable || len(doc.Warnings) != 0 {
		t.Errorf("header: %+v", doc)
	}
	want := status.SummaryJSON{TotalDirectories: 3, TotalUsed: 966656 + 4096 + 100,
		TotalQuota: 1048576 + 1073741824, WarningCount: 1, FailedCount: 1}
	if doc.Summary != want {
		t.Errorf("summary = %+v, want %+v", doc.Summary, want)
	}
	var names []string
	for _, q := range doc.Quotas {
		names = append(names, str(q.Directory)+" "+str(q.Status)+" "+str(q.PVName)+" "+str(q.QuotaStatus)+" "+str(q.QuotaStatusReason))
	}
	if !slices.Equal(names, []string{
		"gone <null> pv-broken failed EnforcementFailed",
		"pvc-full warning pv-full <null> <null>",
		"pvc-low ok <null> <null> <null>",
		"pvc-none no_quota <null> <null> <null>",
	}) {
		t.Errorf("rows = %q", names)
	}
	full, none := doc.Quotas[1], doc.Quotas[3]
	if *full.Used != 966656 || *full.Quota != 1048576 || *full.UsedPct < 92 || *full.UsedPct > 93 {
		t.Errorf("full = %+v", full)
	}
	if none.Quota != nil || none.UsedPct != nil || *none.Used != 100 || doc.Quotas[0].Used != nil {
		t.Errorf("absent values: %+v %+v", none, doc.Quotas[0])
	}
}

// The table stops at 20 rows; a script gets them all.
func TestStatusJSONWithoutCluster(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	base := statusFixture(t, fakeBtrfs{})
	for i := range 30 {
		if err := os.Mkdir(base+"/d"+strings.Repeat("x", i+1), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	var out string
	errOut := capture(t, &os.Stderr, func() {
		out = capture(t, &os.Stdout, func() { runStatus([]string{"--path", base, "--format", "json"}) })
	})
	doc := decodeStrict[status.StatusDocument](t, out)
	if len(doc.Quotas) != 33 || doc.PVStatusAvailable || len(doc.Warnings) != 0 || errOut != "" {
		t.Errorf("rows %d, available %v, warnings %q, stderr %q", len(doc.Quotas), doc.PVStatusAvailable, doc.Warnings, errOut)
	}
}

func TestStatusJSONShowsPartialFailure(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("list", "persistentvolumes", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("connection refused")
	})
	useStatusClient(t, client)
	base := statusFixture(t, fakeBtrfs{reportFails: true})
	var out string
	errOut := capture(t, &os.Stderr, func() {
		out = capture(t, &os.Stdout, func() { runStatus([]string{"--path", base, "--format=json"}) })
	})
	doc := decodeStrict[status.StatusDocument](t, out)
	all := strings.Join(doc.Warnings, "\n")
	for _, want := range []string{"cannot list PersistentVolumes", "connection refused", "quota report failed"} {
		if !strings.Contains(all, want) || !strings.Contains(errOut, want) {
			t.Errorf("no %q in warnings %q / stderr %q", want, doc.Warnings, errOut)
		}
	}
	if doc.PVStatusAvailable || len(doc.Quotas) != 3 {
		t.Errorf("doc = %+v", doc)
	}
}

func TestStatusJSONHasTheBasenameWarning(t *testing.T) {
	useStatusClient(t, fake.NewSimpleClientset(nfsPV("a", "/other/pvc-low", "applied")))
	base := statusFixture(t, fakeBtrfs{})
	var out string
	capture(t, &os.Stderr, func() {
		out = capture(t, &os.Stdout, func() { runStatus([]string{"--path", base, "--format=json"}) })
	})
	doc := decodeStrict[status.StatusDocument](t, out)
	if len(doc.Warnings) != 1 || !strings.Contains(doc.Warnings[0], "--nfs-server-path") {
		t.Errorf("warnings = %q", doc.Warnings)
	}
}

func TestTopJSON(t *testing.T) {
	base := statusFixture(t, fakeBtrfs{})
	out := capture(t, &os.Stdout, func() { runTop([]string{"--path", base, "--format=json", "-n", "2"}) })
	doc := decodeStrict[status.TopDocument](t, out)
	if strings.Count(out, "\n") != 1 || len(doc.Quotas) != 2 || str(doc.Quotas[0].Directory) != "pvc-full" ||
		len(doc.Warnings) != 0 {
		t.Errorf("out = %q", out)
	}
}

func TestTopJSONShowsReportFailure(t *testing.T) {
	base := statusFixture(t, fakeBtrfs{reportFails: true})
	var out string
	capture(t, &os.Stderr, func() {
		out = capture(t, &os.Stdout, func() { runTop([]string{"--path", base, "--format=json"}) })
	})
	doc := decodeStrict[status.TopDocument](t, out)
	if len(doc.Warnings) != 1 || !strings.Contains(doc.Warnings[0], "quota report failed") {
		t.Errorf("warnings = %q", doc.Warnings)
	}
}

func TestAuditJSON(t *testing.T) {
	file := auditFile(t)
	out := capture(t, &os.Stdout, func() { runAudit([]string{"--file", file, "--format=json", "--limit=2"}) })
	doc := decodeStrict[audit.Document](t, out)
	if doc.Total != 2 || len(doc.Entries) != 2 || str(doc.Entries[0].PVName) != "pv-b" ||
		str(doc.Entries[0].Reason) != "pv_deleted" || str(doc.Entries[1].Error) != "boom" ||
		doc.Entries[1].Policy == nil || doc.Entries[1].Policy.Outcome != "ClampedToMax" ||
		doc.Entries[1].NewQuota != nil {
		t.Errorf("doc = %+v", doc)
	}
	empty := capture(t, &os.Stdout, func() { runAudit([]string{"--file", file, "--format=json", "--pv=absent"}) })
	if !bytes.Contains([]byte(empty), []byte(`"entries": []`)) || decodeStrict[audit.Document](t, empty).Total != 0 {
		t.Errorf("empty = %q", empty)
	}
}
