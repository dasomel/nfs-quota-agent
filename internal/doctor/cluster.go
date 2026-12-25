package doctor

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/dasomel/nfs-quota-agent/internal/agent"
	"github.com/dasomel/nfs-quota-agent/internal/pvpath"
)

// The chart's default nodeSelector.
const nodeLabel, nodeLabelValue = "nfs-server", "true"

type volume struct {
	name, server string // server as the PV writes it; "" if it names none
	local        pvpath.LocalPath
}

// cluster is the PV list, fetched once: volumes are the agent's Bound ones,
// others counts the Bound NFS PVs that are not the agent's.
type cluster struct {
	listed  bool
	volumes []volume
	others  int
	err     error
}

func (r *run) listCluster() cluster {
	if r.cluster.listed {
		return r.cluster
	}
	c := cluster{listed: true}
	client, err := r.env.Client()
	if err == nil {
		ctx, cancel := context.WithTimeout(r.ctx, apiTimeout)
		defer cancel()
		var list *v1.PersistentVolumeList
		if list, err = client.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{}); err == nil {
			for i := range list.Items {
				pv := &list.Items[i]
				nfsPath := pvpath.NFSPath(pv)
				if pv.Status.Phase != v1.VolumeBound || nfsPath == "" {
					continue
				}
				if !agent.ManagesPV(pv, r.opts.ProvisionerName, r.opts.ProcessAllNFS) {
					c.others++
					continue
				}
				local := pvpath.ToLocal(nfsPath, r.opts.NFSServerPath, r.opts.NFSBasePath)
				c.volumes = append(c.volumes, volume{pv.Name, serverOf(pv), local})
			}
		}
	}
	c.err = err
	r.cluster = c
	return c
}

// serverOf is the NFS server a PV names, not resolved.
func serverOf(pv *v1.PersistentVolume) string {
	switch {
	case pv.Spec.NFS != nil:
		return pv.Spec.NFS.Server
	case pv.Spec.CSI != nil:
		return pv.Spec.CSI.VolumeAttributes["server"]
	}
	return ""
}

// statSkipped is the finding for a volume directory that may exist but cannot
// be looked at.
func statSkipped(pv string, err error) Check {
	return result(Skipped, fmt.Sprintf("cannot check the directory of PV %s: %v; run doctor as root, as it normally is", pv, err))
}

// D3: a wrong path is a fail only when the PVs name one NFS server and more
// than half of them, at least two, are mapped by last element or have no
// directory. Reason: single strays are normal (deleted directories, hand-made
// PVs), and with several servers the others' volumes are never here. Cost: a
// wrong path on a host with one PV, or with several servers, only warns; server
// names are compared as written, so two names of one server count as two.
// Escape hatch: the finding gives the counts and the servers.
func (r *run) serverPath() Check {
	if !r.baseOK {
		return result(Skipped, "base-path failed")
	}
	c := r.listCluster()
	manual := "kubectl get pv -o custom-columns=NAME:.metadata.name,SERVER:.spec.nfs.server,PATH:.spec.nfs.path"
	if c.err != nil {
		return result(Skipped, fmt.Sprintf("PersistentVolumes not listed: %v", c.err)).with(manual, docNoStatus)
	}
	// nfsExport.hostPath is only known to the kubelet; say what the mount shows.
	host := "; nfsExport.hostPath is not visible from here, so it was not compared"
	if m := r.host.Mount; m != nil {
		host = fmt.Sprintf("; nfsExport.hostPath is not visible from here (the base path shows %s of %s)", m.Root, m.Device)
	}
	total := len(c.volumes)
	if total == 0 {
		if c.others > 0 {
			return result(Warn, fmt.Sprintf("%d Bound NFS PVs exist and none of them is this agent's (provisioner %s)%s",
				c.others, r.opts.ProvisionerName, host)).
				with("Set --provisioner-name (config.provisionerName) to the PVs' provisioner, or --process-all-nfs.", docNoStatus)
		}
		return result(Skipped, "no Bound PV of this agent to compare with"+host)
	}
	var direct, fallback, missing int
	var example string
	servers := map[string]int{}
	for _, v := range c.volumes {
		if v.server != "" {
			servers[v.server]++
		}
		if v.local.Fallback {
			fallback++
		} else {
			direct++
		}
		info, err := os.Stat(v.local.Path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return statSkipped(v.name, err).with(manual, docNoStatus)
		}
		absent := err != nil || !info.IsDir() || !pvpath.Contains(r.opts.NFSBasePath, v.local.Path)
		if absent {
			missing++
		}
		if example == "" && (absent || v.local.Fallback) {
			example = fmt.Sprintf(", for example PV %s at %s", v.name, v.local.Path)
		}
	}
	finding := strings.Join([]string{
		fmt.Sprintf("%d Bound PVs: %d directly under %s", total, direct, r.opts.NFSServerPath),
		fmt.Sprintf("%d by last path element", fallback),
		fmt.Sprintf("%d with no directory here", missing),
	}, ", ") + example + host
	fix := "Set --nfs-server-path (config.nfsServerPath) to the path the PVs name, and nfsExport.hostPath to the " +
		"directory the server exports there; PVs of another NFS server are expected to be missing."
	switch {
	case len(servers) > 1 && fallback+missing > 0:
		var list []string
		for _, name := range slices.Sorted(maps.Keys(servers)) {
			list = append(list, fmt.Sprintf("%s (%d)", name, servers[name]))
		}
		return result(Warn, fmt.Sprintf("%s; the PVs name %d NFS servers, %s: volumes of the other servers are expected "+
			"to be missing here", finding, len(servers), strings.Join(list, ", "))).
			with("Compare the servers with this host; only PVs naming this host must be found. "+manual, docNoStatus)
	case fallback > 1 && 2*fallback > total || missing > 1 && 2*missing > total:
		return result(Fail, finding).with(fix, docNoStatus)
	case fallback > 0 || missing > 0:
		return result(Warn, finding).with(fix, docNoStatus)
	}
	return result(OK, finding)
}

// D4: the node name is taken from the hostname. Reason: the chart passes no
// node name and grants no access to nodes. Cost: in the pod the hostname is the
// pod's, so the check is skipped there. Escape hatch: the printed command.
func (r *run) nodeLabel() Check {
	name := "<node>"
	if r.host.Hostname != nil {
		name = strings.ToLower(*r.host.Hostname)
	}
	manual := "kubectl get node <node> --show-labels   # expect " + nodeLabel + "=" + nodeLabelValue
	client, err := r.env.Client()
	if err != nil {
		return result(Skipped, fmt.Sprintf("node not read: %v", err)).with(manual, docNoStatus)
	}
	ctx, cancel := context.WithTimeout(r.ctx, apiTimeout)
	defer cancel()
	node, err := client.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return result(Skipped, fmt.Sprintf("node %s not read: %v", name, err)).with(manual, docNoStatus)
	}
	if node.Labels[nodeLabel] == nodeLabelValue {
		return result(OK, fmt.Sprintf("node %s has %s=%s", name, nodeLabel, nodeLabelValue))
	}
	return result(Warn, fmt.Sprintf("node %s lacks %s=%s, the chart's default nodeSelector", name, nodeLabel, nodeLabelValue)).
		with(fmt.Sprintf("Run 'kubectl label node %s %s=%s', unless nodeSelector was changed.", name, nodeLabel, nodeLabelValue), docNoStatus)
}
