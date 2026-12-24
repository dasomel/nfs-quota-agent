package main

import (
	"context"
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

const statusPVTimeout = 5 * time.Second

// statusPVs returns PV apply status for the status command, or nil when there
// is no cluster to ask.
//
// D24: PV data is optional. status keeps working on a bare NFS node, so no
// cluster means today's output with no message; only an explicit --kubeconfig
// that fails is reported, on stderr. Needs nothing but list persistentvolumes.
func statusPVs(kubeconfig, nfsServerPath, basePath string) []status.PVStatus {
	var config *rest.Config
	var err error
	if kubeconfig != "" {
		config, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
	} else {
		config, err = rest.InClusterConfig()
	}
	var pvs []status.PVStatus
	if err == nil {
		var client kubernetes.Interface
		if client, err = kubernetes.NewForConfig(config); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), statusPVTimeout)
			defer cancel()
			pvs, err = listPVStatuses(ctx, client, nfsServerPath, basePath)
		}
	}
	if err != nil && kubeconfig != "" {
		fmt.Fprintf(os.Stderr, "Warning: PV apply status unavailable: %v\n", err)
	}
	return pvs
}

// listPVStatuses maps PVs to local directories the way the dashboard does:
// direct mappings before basename fallbacks, then by name, and no path for a
// result outside basePath.
func listPVStatuses(ctx context.Context, client kubernetes.Interface, nfsServerPath, basePath string) ([]status.PVStatus, error) {
	list, err := client.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	type mapped struct {
		status.PVStatus
		fallback bool
	}
	var all []mapped
	for i := range list.Items {
		pv := &list.Items[i]
		nfsPath := pvpath.NFSPath(pv)
		failed := pv.Annotations[agent.AnnotationQuotaStatus] == agent.QuotaStatusFailed
		if nfsPath == "" && !failed {
			continue
		}
		local := pvpath.ToLocal(nfsPath, nfsServerPath, basePath)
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
