// Command calibrate compares the engine model with the A100 measurements, in virtual time.
//
//	go run ./cmd/calibrate              # table for the built-in a100-35b profile
//	go run ./cmd/calibrate -fit         # coordinate-descent fit of the six cost parameters
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"text/tabwriter"
	"time"

	"mockllm/calib"
	"mockllm/engine"
)

func main() {
	profile := flag.String("profile", "a100-35b", "profile to compare")
	fit := flag.Bool("fit", false, "fit the cost parameters to the acceptance set")
	seed := flag.Uint64("seed", 1, "random seed for the sharegpt-like lengths")
	flag.Parse()

	p, err := engine.Lookup(*profile)
	if err != nil {
		log.Fatal(err)
	}
	if *fit {
		p = search(p, *seed)
		fmt.Printf("best: StepBase=%v PerDecodeSeq=%v PerContextToken=%v PerPrefillToken=%v RequestOverhead=%v PerInputTokenOverhead=%v\n\n",
			p.StepBase, p.PerDecodeSeq, p.PerContextToken, p.PerPrefillToken, p.RequestOverhead, p.PerInputTokenOverhead)
	}
	table(p, *seed)
}

// search does coordinate descent: each parameter in turn is scaled by a set of factors and the
// best value kept, with shrinking steps.
func search(p engine.Profile, seed uint64) engine.Profile {
	params := []*time.Duration{&p.StepBase, &p.PerDecodeSeq, &p.PerContextToken, &p.PerPrefillToken, &p.RequestOverhead, &p.PerInputTokenOverhead}
	for _, q := range params {
		if *q == 0 {
			*q = time.Nanosecond * 20 // start every parameter above zero so scaling can move it
		}
	}
	best, _ := calib.Error(p, seed)
	for _, step := range []float64{2, 1.5, 1.2, 1.08, 1.03} {
		for range 4 {
			improved := false
			for _, q := range params {
				orig := *q
				for _, f := range []float64{step, 1 / step} {
					*q = max(time.Nanosecond, time.Duration(float64(orig)*f))
					if e, _ := calib.Error(p, seed); e < best {
						best, orig, improved = e, *q, true
					}
				}
				*q = orig
			}
			if !improved {
				break
			}
		}
	}
	return p
}

func table(p engine.Profile, seed uint64) {
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 1, ' ', tabwriter.AlignRight)
	fmt.Fprintln(w, "scenario\tconc\t\tout tok/s\tTTFT p50\tTTFT p99\tTPOT p50\tTPOT p99\tp50 err TTFT\tp50 err TPOT\t")
	for _, m := range calib.A100 {
		r := calib.RunMeasured(p, m, seed)
		mark := ""
		if calib.InTolerance(m) {
			mark = "*"
		}
		fmt.Fprintf(w, "%s\t%d\tA100\t%.0f\t%.0f\t%.0f\t%.1f\t%.1f\t\t\t\n",
			m.Scenario, m.Concurrency, m.OutTokPerS, m.TTFTp50, m.TTFTp99, m.TPOTp50, m.TPOTp99)
		fmt.Fprintf(w, "\t\tmock\t%.0f\t%.0f\t%.0f\t%.1f\t%.1f\t%+.0f%%%s\t%+.0f%%%s\t\n",
			r.OutputTokPerS, r.TTFTp50, r.TTFTp99, r.TPOTp50, r.TPOTp99,
			100*(r.TTFTp50/m.TTFTp50-1), mark, 100*(r.TPOTp50/m.TPOTp50-1), mark)
	}
	w.Flush()
	meanLog, worst := calib.Error(p, seed)
	fmt.Printf("\nacceptance set (*: short and long, concurrency 1–64): mean |log error| %.3f, worst p50 error %.0f%% (tolerance 20%%)\n",
		meanLog, 100*worst)
}
