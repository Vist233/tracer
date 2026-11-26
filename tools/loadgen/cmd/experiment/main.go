// Command experiment runs one experiment spec with the real binaries:
//
//	experiment -spec experiments/e1.json -gateway bin/gateway -mock bin/mockllm -out results/e1
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"loadgen/experiment"
)

func main() {
	spec := flag.String("spec", "", "experiment spec (JSON)")
	gateway := flag.String("gateway", "bin/load/gateway", "gateway binary")
	mock := flag.String("mock", "bin/load/mockllm", "mock binary")
	data := flag.String("data", "../datasets", "dataset directory")
	gwPrefix := flag.String("gateway-prefix", "", "command before the gateway, for example: taskset -c 0-3")
	mockPrefix := flag.String("mock-prefix", "", "command before the mock")
	out := flag.String("out", "", "result folder")
	flag.Parse()
	if err := run(*spec, *data, *out, experiment.Procs{Gateway: *gateway, Mock: *mock,
		GatewayPrefix: strings.Fields(*gwPrefix), MockPrefix: strings.Fields(*mockPrefix)}); err != nil {
		fmt.Fprintln(os.Stderr, "experiment:", err)
		os.Exit(1)
	}
}

func run(path, data, out string, p experiment.Procs) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	s, err := experiment.ReadSpec(b)
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(out, "runs.json")); out == "" || err == nil {
		return fmt.Errorf("result folder %q must be new", out)
	}
	s.Workload.Data = data
	commit, _ := exec.Command("git", "describe", "--always", "--dirty", "--abbrev=12").Output()
	if v := os.Getenv("TRACER_COMMIT"); v != "" { // no git inside the test container
		commit = []byte(v)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	p.Work = filepath.Join(out, "work")
	if _, err := experiment.Do(ctx, s, out, strings.TrimSpace(string(commit)), p.Exec, func(m string) { fmt.Println(m) }); err != nil {
		return err
	}
	t, err := os.ReadFile(filepath.Join(out, "table.md"))
	fmt.Print(string(t))
	return err
}
