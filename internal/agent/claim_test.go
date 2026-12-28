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

package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// Another Bound PV's claim to the directory's ID counts only while it is applied
// with it (D30), so that two PVs cannot keep each other from being applied.

// onOneDirectory has pv-0 and pv-new, each under its own name, on a directory
// tagged with tagged's project, after a restart. lines is the PV the projects
// file gives the path, "" for none; applied is which PVs say applied.
func onOneDirectory(t *testing.T, f *ownerFixture, tagged, lines string, applied map[string]bool) (id func(string) string) {
	t.Helper()
	id = func(name string) string {
		return fmt.Sprint(f.a.hashProjectName("pv_" + strings.ReplaceAll(name, "-", "_")))
	}
	f.secondPV(t, 1_000_000)
	for _, name := range []string{"pv-0", "pv-new"} {
		status := QuotaStatusFailed
		if applied[name] {
			status = QuotaStatusApplied
		}
		f.change(t, name, func(pv *v1.PersistentVolume) { pv.Annotations = map[string]string{AnnotationQuotaStatus: status} })
		f.setLimit(t, id(name), 976)
	}
	f.write(t, f.a.projectsFile, "")
	f.write(t, f.a.projidFile, "")
	if lines != "" {
		f.write(t, f.a.projectsFile, id(lines)+":"+f.paths[0]+"\n")
		f.write(t, f.a.projidFile, "pv_"+strings.ReplaceAll(lines, "-", "_")+":"+id(lines)+"\n")
	}
	f.tag(t, f.paths[0], id(tagged))
	f.restart(t, 100_000)
	return id
}

// settles syncs twice, then wants winner applied and tagged, the other PV
// failed, and four more syncs to change nothing.
func settles(t *testing.T, f *ownerFixture, id func(string) string, winner string) {
	t.Helper()
	loser := map[string]string{"pv-0": "pv-new", "pv-new": "pv-0"}[winner]
	f.syncs(t, 2)
	applies, mutations := f.applies(), f.mutations()
	for range 4 {
		f.statusOf(t, winner, QuotaStatusApplied, "")
		if got := f.pv(t, loser).Annotations[AnnotationQuotaStatus]; got != QuotaStatusFailed {
			t.Fatalf("%s = %s", loser, got)
		}
		if got := fmt.Sprint(f.tags[f.paths[0]]); got != id(winner) {
			t.Fatalf("tag = %s, want %s's %s", got, winner, id(winner))
		}
		f.sync(t)
	}
	if f.applies() != applies || f.mutations() != mutations {
		t.Fatalf("commands repeated: %q", f.limitArgs(applies))
	}
}

func other(name string) string {
	return map[string]string{"pv-0": "pv-new", "pv-new": "pv-0"}[name]
}

// An older projects file restored: the PV it gives the path ends up with it,
// at once if the tagged one does not say applied, else a sync later.
func TestRestoredFileWithAnotherPVsTag(t *testing.T) {
	for _, tagged := range []string{"pv-0", "pv-new"} {
		for _, healthy := range []bool{true, false} {
			t.Run(fmt.Sprintf("tag=%s/applied=%v", tagged, healthy), func(t *testing.T) {
				forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
					lined := other(tagged)
					id := onOneDirectory(t, f, tagged, lined, map[string]bool{tagged: healthy, lined: !healthy})
					applies := f.applies()
					f.sync(t)
					want := id(lined) + "=976"
					if healthy {
						want = ""
					}
					if got := f.limitArgs(applies); got != want {
						t.Fatalf("first sync: limits %q, want %q", got, want)
					}
					f.sync(t)
					if got := f.limitArgs(applies); got != id(lined)+"=976" {
						t.Fatalf("second sync: limits %q", got)
					}
					settles(t, f, id, lined)
				})
			})
		}
	}
}

// The lines lost: a tagged PV that says applied keeps the directory, from the
// first sync after a restart; one that does not is no hindrance.
func TestLostLinesWithAnotherPVsTag(t *testing.T) {
	for _, tagged := range []string{"pv-0", "pv-new"} {
		for _, healthy := range []bool{true, false} {
			t.Run(fmt.Sprintf("tag=%s/applied=%v", tagged, healthy), func(t *testing.T) {
				forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
					id := onOneDirectory(t, f, tagged, "", map[string]bool{tagged: healthy, other(tagged): !healthy})
					applies := f.applies()
					f.sync(t)
					winner := tagged
					// Without a claim the first in the list takes it.
					if !healthy {
						winner = "pv-0"
					}
					if got := f.limitArgs(applies); got != id(winner)+"=976" {
						t.Fatalf("first sync: limits %q, want %s's", got, winner)
					}
					settles(t, f, id, winner)
				})
			})
		}
	}
}

// Before anything is recorded the annotation alone protects the other PV.
func TestAppliedPVIsProtectedAfterARestart(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		onOneDirectory(t, f, "pv-new", "", map[string]bool{"pv-new": true})
		applies := f.applies()
		_, err := f.try(t, "pv-0", false)
		if !errors.Is(err, errUnsafeShrink) || !strings.Contains(err.Error(), "PV pv-new") || f.applies() != applies {
			t.Fatalf("err = %v, limits %q", err, f.limitArgs(applies))
		}
	})
}

// A record decides: a PV applied under another ID has no claim by its name, a
// failed one none at all.
func TestClaimOfARecordedPV(t *testing.T) {
	for name, c := range map[string]struct {
		status  string
		refused bool
	}{
		"applied":          {status: QuotaStatusApplied, refused: true},
		"status not saved": {refused: true},
		"failed":           {status: QuotaStatusFailed},
	} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				f.write(t, f.a.projectsFile, "")
				f.write(t, f.a.projidFile, "")
				f.secondPV(t, 2_000_000)
				f.change(t, "pv-0", func(pv *v1.PersistentVolume) { pv.Annotations[AnnotationQuotaStatus] = c.status })
				data := uint64(0)
				f.walking(&data)
				applies := f.applies()
				err := f.a.ensureQuota(context.Background(), f.pv(t, "pv-new"), 0)
				if errors.Is(err, errUnsafeShrink) != c.refused || (f.applies() == applies) != c.refused {
					t.Fatalf("err = %v, limits %q", err, f.limitArgs(applies))
				}
			})
		})
	}
	t.Run("recorded under another ID", func(t *testing.T) {
		forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
			f.write(t, f.a.projectsFile, "")
			f.write(t, f.a.projidFile, "")
			owner := f.a.quotaOwners["pv-0"]
			owner.projectID++
			f.a.quotaOwners["pv-0"] = owner
			f.secondPV(t, 2_000_000)
			data := uint64(0)
			f.walking(&data)
			if limits, err := f.try(t, "pv-new", false); err != nil || limits == "" {
				t.Fatalf("limits %q, err %v", limits, err)
			}
		})
	})
}

// A foreign directory too large to walk in time stays refused until it is given
// the volume's ID by hand, as the error names it.
func TestForeignDirectoryTooLargeToWalkIsTaggedByHand(t *testing.T) {
	for name, before := range map[string]func(t *testing.T, f *ownerFixture){
		"applied before": func(*testing.T, *ownerFixture) {},
		"new, no line":   func(t *testing.T, f *ownerFixture) { f.forget(t) },
		"new, own line, no row": func(t *testing.T, f *ownerFixture) {
			f.forget(t)
			f.write(t, f.a.projectsFile, f.projects)
			f.write(t, f.a.projidFile, f.projid)
			f.removeLimit(t, f.own)
			f.dropRow(f.own)
		},
		"restarted, no line": func(t *testing.T, f *ownerFixture) {
			f.forget(t)
			f.restart(t, 0)
		},
	} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				before(t, f)
				f.foreignTag(t)
				f.a.usageWalk = func(context.Context, string) (uint64, error) { return 0, context.DeadlineExceeded }
				setCapacity(t, f.a, "pv-0", 2_000_000)
				applies := f.applies()
				f.syncs(t, 3)
				err := f.a.ensureQuota(context.Background(), f.pv(t, "pv-0"), 0)
				if !errors.Is(err, errUnsafeShrink) || !strings.Contains(err.Error(), "not the "+f.own+" of PV pv-0") || f.applies() != applies {
					t.Fatalf("err = %v, limits %q", err, f.limitArgs(applies))
				}
				f.tag(t, f.paths[0], f.own)
				f.sync(t)
				f.statusOf(t, "pv-0", QuotaStatusApplied, "")
			})
		})
	}
}

// A walk that found too much is not overruled by the volume's ID on the
// directory, nor a failed one by another ID. A directory left without an ID is
// under no limit, so it gets one (D52).
func TestTaggingByHandOverrulesOnlyAFailedWalk(t *testing.T) {
	for name, c := range map[string]struct {
		used uint64
		err  error
		tag  func(f *ownerFixture) string
	}{
		"too much, own ID": {used: 3_000_000, tag: func(f *ownerFixture) string { return f.own }},
		"failed, other ID": {err: context.DeadlineExceeded, tag: func(*ownerFixture) string { return "4343" }},
		"failed, no ID":    {err: context.DeadlineExceeded, tag: func(*ownerFixture) string { return "0" }},
	} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				f.forget(t)
				f.foreignTag(t)
				f.a.usageWalk = func(context.Context, string) (uint64, error) { return c.used, c.err }
				setCapacity(t, f.a, "pv-0", 2_000_000)
				f.sync(t)
				f.tag(t, f.paths[0], c.tag(f))
				if id := c.tag(f); id != "0" {
					f.setLimit(t, id, 8000)
				}
				applies := f.applies()
				f.syncs(t, 3)
				if c.tag(f) == "0" {
					f.statusOf(t, "pv-0", QuotaStatusApplied, "")
					return
				}
				if f.applies() != applies {
					t.Fatalf("limits %q", f.limitArgs(applies))
				}
				f.statusOf(t, "pv-0", QuotaStatusFailed, "UnsafeShrinkRejected")
			})
		})
	}
}

// A limit in force is applied again without a walk (D21), also when the lines
// naming the directory's ID go between the report and the apply.
func TestReassertIsNotWalked(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.restoreOlder(t, 0)
		f.tag(t, f.paths[0], f.stale)
		f.restart(t, 0)
		f.a.usageWalk = func(context.Context, string) (uint64, error) { t.Fatal("walked"); return 0, nil }
		t.Cleanup(quota.SetProjectIDReaderForTesting(func(path string) (uint32, error) {
			f.write(t, f.a.projectsFile, "")
			f.write(t, f.a.projidFile, "")
			return f.tags[path], nil
		}))
		limits, err := f.try(t, "pv-0", true)
		if err != nil || limits != f.own+"=976" {
			t.Fatalf("limits %q, err %v", limits, err)
		}
	})
}

// Data of exactly the enforced size fits.
func TestForeignDirectoryExactlyFull(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.tags[f.paths[0]] = foreignID
		data := uint64(1953 * 1024)
		f.walking(&data)
		f.applied(t, 2_000_000)
	})
}

// Whose an ID is, case by case. 777 is not what an apply would pick.
func TestProjectIDOwnership(t *testing.T) {
	f := newOwnerFixture(t, quota.FSTypeXFS)
	pv, path := f.pv(t, "pv-0"), f.paths[0]
	derived := f.a.hashProjectName("pv_pv_0")
	record := quotaOwner{uid: pv.UID, path: path, projectID: 777}
	otherUID, otherPath := record, record
	otherUID.uid, otherPath.path = "gone", "/elsewhere"
	for name, c := range map[string]struct {
		record     *quotaOwner
		named      bool // the projid file names 777 as the PV's
		status     string
		id         uint32
		own, holds bool
	}{
		"record":                       {record: &record, id: 777, own: true, holds: true},
		"record, status applied":       {record: &record, status: QuotaStatusApplied, id: 777, own: true, holds: true},
		"record, failed":               {record: &record, status: QuotaStatusFailed, id: 777, own: true},
		"record of another UID":        {record: &otherUID, id: 777},
		"record on another path":       {record: &otherPath, status: QuotaStatusApplied, id: 777},
		"recorded under another ID":    {record: &record, status: QuotaStatusApplied, id: derived, own: true},
		"named by projid, applied":     {named: true, status: QuotaStatusApplied, id: 777, own: true, holds: true},
		"derived, applied":             {status: QuotaStatusApplied, id: derived, own: true, holds: true},
		"derived, no status":           {id: derived, own: true},
		"derived, failed":              {status: QuotaStatusFailed, id: derived, own: true},
		"neither record nor derived":   {status: QuotaStatusApplied, id: 777},
		"record of another UID, again": {record: &otherUID, status: QuotaStatusApplied, id: derived, own: true, holds: true},
	} {
		t.Run(name, func(t *testing.T) {
			f.a.quotaOwners, f.a.knownProjectIDs = map[string]quotaOwner{}, map[uint32]string{}
			if c.record != nil {
				f.a.quotaOwners[pv.Name] = *c.record
			}
			if c.named {
				f.a.knownProjectIDs[777] = "pv_pv_0"
			}
			asked := pv.DeepCopy()
			asked.Annotations = map[string]string{AnnotationQuotaStatus: c.status}
			if own := f.a.isProjectIDOf(asked, path, c.id); own != c.own {
				t.Errorf("isProjectIDOf = %v", own)
			}
			if holds := f.a.holdsProjectID(asked, path, c.id); holds != c.holds {
				t.Errorf("holdsProjectID = %v", holds)
			}
		})
	}
}
