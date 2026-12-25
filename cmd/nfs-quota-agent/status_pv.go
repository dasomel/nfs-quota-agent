package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/dasomel/nfs-quota-agent/internal/agent"
	"github.com/dasomel/nfs-quota-agent/internal/pvpath"
	"github.com/dasomel/nfs-quota-agent/internal/status"
)

// statusPVTimeout bounds the PV listing; a variable so a test can shorten it.
var statusPVTimeout = 5 * time.Second

// newStatusClient returns the client for --kubeconfig, or the in-cluster one. It
// is a variable so tests can supply a client.
var newStatusClient = func(kubeconfig string) (kubernetes.Interface, error) {
	var config *rest.Config
	var err error
	if kubeconfig != "" {
		config, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
	} else {
		config, err = rest.InClusterConfig()
	}
	if err != nil {
		return nil, err
	}
	return kubernetes.NewForConfig(config)
}

// statusPVs returns PV apply status for the status command, or nil when there
// is no cluster to ask.
//
// D24: PV data is optional. status keeps working on a bare NFS node: with no
// cluster (no --kubeconfig, not in a pod) the output is unchanged and silent.
// When a cluster is there but the PVs cannot be listed, say so on stderr, or the
// missing failures would read as "nothing failed". The exit code is unchanged.
// Needs nothing but list persistentvolumes.
func statusPVs(kubeconfig, nfsServerPath, basePath string) []status.PVStatus {
	return statusPVData(kubeconfig, nfsServerPath, basePath).PVs
}

// statusPVData is statusPVs with what the JSON document also reports: whether
// the PVs could be listed, and the warnings printed on stderr.
func statusPVData(kubeconfig, nfsServerPath, basePath string) status.PVData {
	var data status.PVData
	warn := func(msg string) {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", msg)
		data.Warnings = append(data.Warnings, msg)
	}
	client, err := newStatusClient(kubeconfig)
	if kubeconfig == "" && errors.Is(err, rest.ErrNotInCluster) {
		return data
	}
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), statusPVTimeout)
		defer cancel()
		data.PVs, err = listPVs(ctx, client, nfsServerPath, basePath, warn)
		data.Available = err == nil
	}
	if err != nil {
		data.Unread = true
		warn("cannot list PersistentVolumes, apply status is not shown: " + status.Sanitize(err.Error()))
	}
	return data
}

// listPVStatuses maps PVs to local directories the way the dashboard does:
// direct mappings before basename fallbacks, then by name, and no path for a
// result outside basePath.
func listPVStatuses(ctx context.Context, client kubernetes.Interface, nfsServerPath, basePath string) ([]status.PVStatus, error) {
	return listPVs(ctx, client, nfsServerPath, basePath, func(msg string) { fmt.Fprintf(os.Stderr, "Warning: %s\n", msg) })
}

// listPVs is listPVStatuses with the caller receiving the warnings.
func listPVs(ctx context.Context, client kubernetes.Interface, nfsServerPath, basePath string,
	warn func(string)) ([]status.PVStatus, error) {
	list, err := client.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	type mapped struct {
		status.PVStatus
		fallback bool
	}
	var all []mapped
	warned := false
	for i := range list.Items {
		pv := &list.Items[i]
		nfsPath := pvpath.NFSPath(pv)
		failed := pv.Annotations[agent.AnnotationQuotaStatus] == agent.QuotaStatusFailed
		if nfsPath == "" && !failed {
			continue
		}
		local := pvpath.ToLocal(nfsPath, nfsServerPath, basePath)
		// D28: as the agent warns for the same mapping; once per run is enough.
		if local.Fallback && nfsPath != "" && !warned {
			warned = true
			warn(fmt.Sprintf("PV %s path %s is not under --nfs-server-path %s, so it is matched to a "+
				"directory by its last path element only; set --nfs-server-path to the NFS server's export path.",
				status.Sanitize(pv.Name), status.Sanitize(nfsPath), status.Sanitize(nfsServerPath)))
		}
		m := mapped{PVStatus: status.PVStatus{PVName: pv.Name, Failed: failed}, fallback: local.Fallback}
		if nfsPath != "" && pvpath.Contains(basePath, local.Path) {
			m.Path = local.Path
		}
		if failed {
			m.Reason = pv.Annotations[agent.AnnotationQuotaStatusReason]
		}
		m.EnforcedBytes, _ = strconv.ParseUint(pv.Annotations[agent.AnnotationEnforcedLimitBytes], 10, 63)
		all = append(all, m)
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].fallback != all[j].fallback {
			return !all[i].fallback
		}
		return all[i].PVName < all[j].PVName
	})
	out := make([]status.PVStatus, 0, len(all))
	for _, m := range all {
		out = append(out, m.PVStatus)
	}
	return out, nil
}
