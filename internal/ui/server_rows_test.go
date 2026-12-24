/*
Copyright 2024 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package ui

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/dasomel/nfs-quota-agent/internal/pvpath"
)

func apiRows(t *testing.T, srv *Server) []map[string]interface{} {
	t.Helper()
	w := httptest.NewRecorder()
	srv.handleAPIQuotas(w, httptest.NewRequest(http.MethodGet, "/api/quotas", nil))
	var rows []map[string]interface{}
	decodeJSON(t, w.Body, &rows)
	return rows
}

func apiStatus(t *testing.T, srv *Server) map[string]interface{} {
	t.Helper()
	w := httptest.NewRecorder()
	srv.handleAPIStatus(w, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	var resp map[string]interface{}
	decodeJSON(t, w.Body, &resp)
	return resp
}

func failedCount(t *testing.T, srv *Server) float64 {
	t.Helper()
	n, _ := apiStatus(t, srv)["summary"].(map[string]interface{})["failedCount"].(float64)
	return n
}

func rowsByPV(rows []map[string]interface{}) map[string]map[string]interface{} {
	out := map[string]map[string]interface{}{}
	for _, r := range rows {
		out[r["pvName"].(string)] = r
	}
	return out
}

func appliedPV(name, path string) *v1.PersistentVolume {
	pv := failedPV(name, path, "", "")
	pv.Annotations = map[string]string{"nfs.io/quota-status": "applied"}
	return pv
}

// The StorageClass rejection only happens on the basename-fallback path, and
// the directory for that basename need not exist.
func TestFailedFallbackPVWithoutDirectoryIsListed(t *testing.T) {
	srv := &Server{basePath: t.TempDir(), nfsServerPath: "/export", client: fake.NewSimpleClientset(
		failedPV("sc", "/elsewhere/pvc-sc", "StorageClassBindingPathFallbackRejected", ""),
	)}
	rows := apiRows(t, srv)
	if len(rows) != 1 || rows[0]["pvName"] != "sc" || rows[0]["usageKnown"] != false ||
		rows[0]["namespace"] != "team-a" || rows[0]["pvcName"] != "sc-claim" ||
		rows[0]["quotaStatusReason"] != "StorageClassBindingPathFallbackRejected" {
		t.Fatalf("rows = %v", rows)
	}
	if n := failedCount(t, srv); n != 1 {
		t.Errorf("failedCount = %v", n)
	}
}

func TestPVsSharingAPathDoNotHideEachOther(t *testing.T) {
	base := t.TempDir()
	mustMkdir(t, filepath.Join(base, "pvc-a"))
	mustMkdir(t, filepath.Join(base, "pvc-b"))
	srv := &Server{basePath: base, nfsServerPath: "/export", client: fake.NewSimpleClientset(
		// Same export path: the failed one sorts first, the applied one last.
		failedPV("a-failed", "/export/pvc-a", "EnforcementFailed", ""),
		appliedPV("b-applied", "/export/pvc-a"),
		failedPV("c-failed", "/export/pvc-a", "LimitsNotEnforced", ""),
		// Same basename from another export: the direct mapping owns the row.
		failedPV("a-other", "/elsewhere/pvc-b", "EnforcementFailed", ""),
		appliedPV("z-direct", "/export/pvc-b"),
	)}
	for i := 0; i < 20; i++ { // map iteration order must not matter
		srv.pvCache = pvListing{}
		rows := apiRows(t, srv)
		byPV := rowsByPV(rows)
		if len(rows) != 4 {
			t.Fatalf("rows = %d, want 4: %v", len(rows), rows)
		}
		if byPV["a-failed"]["usageKnown"] != true || byPV["a-failed"]["sharedPath"] != false {
			t.Fatalf("first by name must own the directory row: %v", byPV["a-failed"])
		}
		if byPV["c-failed"]["sharedPath"] != true || byPV["c-failed"]["usageKnown"] != false {
			t.Fatalf("second failed PV = %v", byPV["c-failed"])
		}
		if byPV["b-applied"] != nil {
			t.Fatalf("a non-failed second PV gets no row: %v", byPV["b-applied"])
		}
		if byPV["z-direct"]["usageKnown"] != true || byPV["a-other"]["sharedPath"] != true {
			t.Fatalf("direct mapping must own the row: %v / %v", byPV["z-direct"], byPV["a-other"])
		}
	}
	if n := failedCount(t, srv); n != 3 {
		t.Errorf("failedCount = %v, want 3", n)
	}
}

// A directory re-used by a new claim is shown as that claim's.
func TestRowNamesTheBoundPVOfAReusedDirectory(t *testing.T) {
	base := t.TempDir()
	mustMkdir(t, filepath.Join(base, "reused"))
	old, bound := appliedPV("a-old", "/export/reused"), appliedPV("b-new", "/export/reused")
	old.Status.Phase, bound.Status.Phase = v1.VolumeReleased, v1.VolumeBound
	srv := &Server{basePath: base, nfsServerPath: "/export", client: fake.NewSimpleClientset(old, bound)}
	if rows := apiRows(t, srv); len(rows) != 1 || rows[0]["pvName"] != "b-new" {
		t.Fatalf("rows = %v, want b-new", rows)
	}
}

// Until a claim is bound, a re-used directory is the Released claim's.
func TestRowNamesTheReleasedPVBeforeOtherPhases(t *testing.T) {
	for _, names := range [][2]string{{"a-old", "b-next"}, {"b-old", "a-next"}} {
		base := t.TempDir()
		mustMkdir(t, filepath.Join(base, "reused"))
		old, next := appliedPV(names[0], "/export/reused"), appliedPV(names[1], "/export/reused")
		old.Status.Phase, next.Status.Phase = v1.VolumeReleased, v1.VolumeAvailable
		srv := &Server{basePath: base, nfsServerPath: "/export", client: fake.NewSimpleClientset(old, next)}
		if rows := apiRows(t, srv); len(rows) != 1 || rows[0]["pvName"] != names[0] {
			t.Fatalf("rows = %v, want %s", rows, names[0])
		}
	}
}

// The agent's mapping (pvpath.ToLocal) is used as is; a result outside the
// base path is never shown or joined.
func TestRowsNeverPointOutsideTheBasePath(t *testing.T) {
	base := t.TempDir()
	srv := &Server{basePath: base, nfsServerPath: "/export", client: fake.NewSimpleClientset(
		failedPV("dots", "/export/../etc", "EnforcementFailed", ""),
		failedPV("parent", "/elsewhere/..", "EnforcementFailed", ""),
		failedPV("nopath", "", "EnforcementFailed", ""),
		failedPV("sibling", "/export-b/pvc-x", "EnforcementFailed", ""),
	)}
	rows := apiRows(t, srv)
	if len(rows) != 4 {
		t.Fatalf("rows = %v", rows)
	}
	byPV := rowsByPV(rows)
	for _, name := range []string{"dots", "parent", "nopath"} {
		if byPV[name]["path"] != "" || byPV[name]["directory"] != "" || byPV[name]["usageKnown"] != false {
			t.Errorf("%s = %v", name, byPV[name])
		}
	}
	want := pvpath.ToLocal("/export-b/pvc-x", "/export", base).Path
	if got := byPV["sibling"]["path"].(string); got != want || !pvpath.Contains(base, got) {
		t.Errorf("sibling path = %q, agent maps to %q", got, want)
	}
}

func TestPVListingIsSharedAndShortLived(t *testing.T) {
	client := fake.NewSimpleClientset(failedPV("a", "/export/pvc-a", "EnforcementFailed", ""))
	lists := 0
	client.PrependReactor("list", "persistentvolumes", func(ktesting.Action) (bool, runtime.Object, error) {
		lists++
		return false, nil, nil
	})
	now := time.Unix(1000, 0)
	srv := &Server{basePath: t.TempDir(), nfsServerPath: "/export", client: client, now: func() time.Time { return now }}

	apiStatus(t, srv)
	apiRows(t, srv)
	if lists != 1 {
		t.Errorf("one refresh listed PVs %d times", lists)
	}
	now = now.Add(pvListingTTL)
	apiRows(t, srv)
	if lists != 2 {
		t.Errorf("listing older than the TTL must be read again, lists = %d", lists)
	}
}

func TestPVListFailureIsReportedAndCachedBriefly(t *testing.T) {
	client := fake.NewSimpleClientset(failedPV("a", "/export/pvc-a", "EnforcementFailed", ""))
	fail := true
	client.PrependReactor("list", "persistentvolumes", func(ktesting.Action) (bool, runtime.Object, error) {
		if fail {
			return true, nil, errors.New("forbidden")
		}
		return false, nil, nil
	})
	now := time.Unix(1000, 0)
	srv := &Server{basePath: t.TempDir(), nfsServerPath: "/export", client: client, now: func() time.Time { return now }}
	if got := apiStatus(t, srv)["pvStatusAvailable"]; got != false {
		t.Errorf("pvStatusAvailable = %v, want false", got)
	}
	fail = false
	if got := apiStatus(t, srv)["pvStatusAvailable"]; got != false {
		t.Errorf("the failure was not cached: pvStatusAvailable = %v", got)
	}
	now = now.Add(pvListingErrorTTL)
	if got := apiStatus(t, srv)["pvStatusAvailable"]; got != true {
		t.Errorf("pvStatusAvailable after recovery = %v", got)
	}
}
