package agent

import v1 "k8s.io/api/core/v1"

// ManagesPV reports whether an agent with these settings handles pv, whatever
// its phase. It asks managesPV itself, for callers without a running agent.
func ManagesPV(pv *v1.PersistentVolume, provisionerName string, processAllNFS bool) bool {
	return (&QuotaAgent{provisionerName: provisionerName, processAllNFS: processAllNFS}).managesPV(pv)
}
