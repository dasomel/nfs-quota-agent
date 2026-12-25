package ui

import (
	"fmt"
	"os"
	"os/exec"
	"testing"
)

// TestPageRenderCost prints what one refresh of the quota views costs the page
// with many volumes, for this page and for the one at PAGE_BENCH_BASE (default
// main). It times the page's own work, string building and sorting against the
// stub DOM in Node, not a browser's parsing, layout or paint. No network.
//
//	PAGE_BENCH=1 go test -count=1 -v -run TestPageRenderCost ./internal/ui/
func TestPageRenderCost(t *testing.T) {
	if os.Getenv("PAGE_BENCH") == "" {
		t.Skip("set PAGE_BENCH=1 to measure")
	}
	base := os.Getenv("PAGE_BENCH_BASE")
	if base == "" {
		base = "main"
	}
	// #nosec G204 G702 -- a developer's own ref, passed to git as one argument
	old, err := exec.Command("git", "show", base+":internal/ui/dashboard.html").Output()
	if err != nil {
		t.Fatalf("git show %s: %v", base, err)
	}
	// Volumes: 2% failed, 1% exceeded, 5% warning, the rest ok, in 20
	// namespaces. Every run changes each row, so no table is left as it was.
	const body = `
const n = %d, runs = 7, warmups = 2;
const state = i => i %% 100 < 2 ? { quotaStatus: 'failed', quotaStatusReason: 'EnforcementFailed', usedPct: 40 }
  : i %% 100 < 3 ? { status: 'exceeded', usedPct: 100 } : i %% 100 < 8 ? { status: 'warning', usedPct: 95 } : { usedPct: i %% 89 };
const data = r => Array.from({ length: n }, (_, i) => row(Object.assign({ directory: 'ns' + (i %% 20) + '-claim-' + i,
  path: '/export/ns' + (i %% 20) + '-claim-' + i, pvName: 'pvc-' + i, pvcName: 'claim-' + i, namespace: 'ns' + (i %% 20),
  used: i * 1000, usedStr: r + ' MiB', quota: 1 << 30, quotaStr: '1 GiB' }, state(i))));
const times = [], sorts = [];
for (let r = 0; r < warmups + runs; r++) {
  allQuotas = data(r);
  quotasLoaded = true;
  const start = process.hrtime.bigint();
  renderQuotaViews();
  renderNamespaceSummary(allQuotas);
  drawDirBarChart(allQuotas);
  if (r >= warmups) times.push(Number(process.hrtime.bigint() - start) / 1e6);
}
const bytes = [...elements.values()].reduce((sum, el) => sum + Buffer.byteLength(String(el.innerHTML)), 0);
// Search, filter and sort alone, without building markup.
renderQuotas = () => {};
for (let r = 0; r < warmups + runs; r++) {
  allQuotas = data(r);
  const start = process.hrtime.bigint();
  applyQuotaView();
  if (r >= warmups) sorts.push(Number(process.hrtime.bigint() - start) / 1e6);
}
const stat = a => { a.sort((x, y) => x - y); return a[3].toFixed(1) + ' (' + a[0].toFixed(1) + '-' + a[a.length - 1].toFixed(1) + ')'; };
console.log('refresh ms ' + stat(times) + ' | markup bytes ' + bytes + ' | filter+sort ms ' + stat(sorts));
`
	t.Log("7 runs after 2 warmups, median (min-max)")
	for _, n := range []int{100, 1000, 5000, 20000} {
		for _, page := range []struct{ name, html string }{{base, string(old)}, {"this", dashboardHTML}} {
			t.Log(fmt.Sprintf("rows %5d %-5s ", n, page.name), runScript(t, page.html, fmt.Sprintf(body, n)))
		}
	}
}
