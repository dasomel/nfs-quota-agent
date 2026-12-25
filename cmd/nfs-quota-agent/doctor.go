package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"k8s.io/client-go/kubernetes"

	"github.com/dasomel/nfs-quota-agent/internal/cleanup"
	"github.com/dasomel/nfs-quota-agent/internal/doctor"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

const doctorIgnored = "Accepted so the DaemonSet's arguments can be passed; not used"

// runFlagsError applies run's own validation to the values parsed into fs.
func runFlagsError(fs *flag.FlagSet) error {
	get := func(name string) any { return fs.Lookup(name).Value.(flag.Getter).Get() }
	api := kubeAPIOptions{qps: get("kube-api-qps").(float64), burst: get("kube-api-burst").(int)}
	return errors.Join(api.validate(), validateIntervals(get("sync-interval").(time.Duration),
		get("enable-auto-cleanup").(bool), get("cleanup-interval").(time.Duration),
		get("enable-history").(bool), get("history-interval").(time.Duration)))
}

func doctorCmd(parse parseFunc) {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)

	var (
		opts       doctor.Options
		kubeconfig string
		format     string
	)

	fs.StringVar(&opts.NFSBasePath, "nfs-base-path", "/export", "Local path where NFS is mounted")
	fs.StringVar(&opts.NFSServerPath, "nfs-server-path", "/data", "NFS server's export path")
	fs.StringVar(&opts.ProvisionerName, "provisioner-name", cleanup.DefaultProvisionerName, "The agent's --provisioner-name")
	fs.BoolVar(&opts.ProcessAllNFS, "process-all-nfs", false, "The agent's --process-all-nfs")
	fs.StringVar(&opts.ProjectsFile, "projects-file", cleanup.DefaultProjectsFile, "Projects file the agent writes")
	fs.StringVar(&opts.ProjidFile, "projid-file", cleanup.DefaultProjidFile, "Projid file the agent writes")
	fs.StringVar(&opts.HAActiveFile, "ha-active-file", "", "The agent's --ha-active-file; a standby is not asked about enforcement")
	fs.StringVar(&kubeconfig, "kubeconfig", "", "Path to kubeconfig file (optional, uses in-cluster config if not set)")
	enumVar(fs, &format, "format", "table", outputFormatUsage, "table", "json")
	own := map[string]bool{}
	fs.VisitAll(func(f *flag.Flag) { own[f.Name] = true })

	// D1: every other flag of run is accepted and not used, taken from run's own
	// definitions. Reason: the DaemonSet's arguments work unchanged. Cost: help
	// and completion carry flags that do nothing. Escape hatch: none needed.
	runAgent(func(agentFlags *flag.FlagSet) bool {
		agentFlags.VisitAll(func(f *flag.Flag) {
			if !own[f.Name] {
				fs.Var(f.Value, f.Name, doctorIgnored)
			}
		})
		return false
	})

	fs.Usage = func() {
		fmt.Println("Usage: nfs-quota-agent doctor [flags]")
		fmt.Println("\nCheck whether this host and configuration can enforce quotas. Nothing is changed.")
		fmt.Println("Exit code: 0 no check failed, 1 at least one failed, 2 usage error.")
		fmt.Println("Run it in the agent pod with the DaemonSet's arguments, or on the NFS server node")
		fmt.Println("with --nfs-base-path set to the export directory.")
		fmt.Println("\nFlags:")
		shown := flag.NewFlagSet("doctor", flag.ContinueOnError)
		shown.SetOutput(os.Stdout)
		fs.VisitAll(func(f *flag.Flag) {
			if own[f.Name] {
				shown.Var(f.Value, f.Name, f.Usage)
				shown.Lookup(f.Name).DefValue = f.DefValue
			}
		})
		shown.PrintDefaults()
		fmt.Println("\nEvery other flag of 'run' is accepted and not used; those given are listed on stderr.")
		fmt.Println("The API limit and interval values are validated as 'run' validates them.")
	}

	if !parse(fs) {
		return
	}

	var unused []string
	fs.Visit(func(f *flag.Flag) {
		if !own[f.Name] {
			unused = append(unused, "--"+f.Name)
		}
	})
	if len(unused) > 0 {
		fmt.Fprintf(os.Stderr, "doctor does not use: %s\n", strings.Join(unused, ", "))
	}
	opts.FlagsError = runFlagsError(fs)

	report := doctor.Run(context.Background(), opts, doctor.Env{
		Root:     "/",
		LookPath: quota.LookPath,
		FileID:   doctor.FileID,
		Client:   func() (kubernetes.Interface, error) { return newStatusClient(kubeconfig) },
		Hostname: os.Hostname,
		Now:      time.Now,
	})
	write := doctor.WriteTable
	if format == "json" {
		write = doctor.WriteJSON
	}
	if err := write(os.Stdout, report); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	if report.Failed() {
		os.Exit(1)
	}
}
