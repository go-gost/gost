package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	_ "net/http/pprof"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-gost/core/logger"
	xlogger "github.com/go-gost/x/logger"
	"github.com/judwhite/go-svc"
)

type stringList []string

func (l *stringList) String() string {
	return fmt.Sprintf("%s", *l)
}
func (l *stringList) Set(value string) error {
	*l = append(*l, value)
	return nil
}

var (
	cfgFiles            stringList
	admissionChecksFile string
	outputFormat        string
	services            stringList
	nodes               stringList
	debug               bool
	trace               bool
	apiAddr             string
	metricsAddr         string
	reload              time.Duration
)

func init() {
	log.SetFlags(log.LstdFlags | log.Lshortfile | log.Lmicroseconds)

	if wargsList := splitWorkerArgs(os.Args[1:]); len(wargsList) > 0 {
		var (
			wg  sync.WaitGroup
			ret atomic.Int32
		)

		ctx, cancel := context.WithCancel(context.Background())

		for wid, wargs := range wargsList {
			wg.Go(func() {
				worker(wid, wargs, ctx, &ret)
			})
		}

		wg.Wait()
		cancel()

		os.Exit(int(ret.Load()))
	}
}

// splitWorkerArgs splits args into one group per worker on exact "--"
// tokens. It returns nil when there is no separator, so a normal run is
// unaffected. Arguments are passed through unchanged, so values that
// contain spaces or "--" (such as inline JSON passed to -C) stay intact.
// Empty groups from a leading, trailing or repeated separator are dropped
// instead of spawning a worker with no arguments.
func splitWorkerArgs(args []string) [][]string {
	var groups [][]string
	var group []string
	seenSeparator := false
	for _, arg := range args {
		if arg == "--" {
			seenSeparator = true
			if len(group) > 0 {
				groups = append(groups, group)
				group = nil
			}
			continue
		}
		group = append(group, arg)
	}
	if !seenSeparator {
		return nil
	}
	if len(group) > 0 {
		groups = append(groups, group)
	}
	return groups
}

func worker(id int, args []string, ctx context.Context, ret *atomic.Int32) {
	cmd := exec.CommandContext(ctx, os.Args[0], args...)

	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = append(os.Environ(), fmt.Sprintf("_GOST_ID=%d", id))

	if err := cmd.Run(); err != nil {
		// Context cancellation is expected when one worker exits early.
		// Only log fatal on other errors.
		if ctx.Err() == nil {
			log.Fatal(err)
		}
		return
	}
	if cmd.ProcessState != nil && cmd.ProcessState.Exited() {
		ret.Store(int32(cmd.ProcessState.ExitCode()))
	}
}

// isTestBinary reports whether args come from a `go test` run. It keys on the
// -test.* flags the testing package passes, which works on every GOOS (the
// binary name differs there: gost.test, gost.test.exe, or a renamed copy).
func isTestBinary(args []string) bool {
	for _, arg := range args {
		if strings.HasPrefix(arg, "-test.") {
			return true
		}
	}
	return false
}

func init() {
	// The testing package parses its own flags after package init; parsing our
	// flags here would reject the -test.* flags and exit.
	if isTestBinary(os.Args) {
		return
	}

	var printVersion bool

	flag.Var(&services, "L", "service list")
	flag.Var(&nodes, "F", "chain node list")
	flag.Var(&cfgFiles, "C", "config file(s), URL(s), or inline JSON")
	flag.StringVar(&admissionChecksFile, "admission-checks", "", "local JSON file of startup admission checks")
	flag.BoolVar(&printVersion, "V", false, "print version")
	flag.StringVar(&outputFormat, "O", "", "output format, one of yaml|json format")
	flag.BoolVar(&debug, "D", false, "debug mode")
	flag.BoolVar(&trace, "DD", false, "trace mode")
	flag.StringVar(&apiAddr, "api", "", "api service address")
	flag.StringVar(&metricsAddr, "metrics", "", "metrics service address")
	flag.DurationVar(&reload, "R", 0, "auto reload period (e.g. 30s, 1m)")
	flag.Parse()

	if printVersion {
		fmt.Fprintf(os.Stdout, "gost %s (%s %s/%s)\n",
			getVersion(), runtime.Version(), runtime.GOOS, runtime.GOARCH)
		os.Exit(0)
	}
}

func main() {
	// Disable Multipath TCP by default to mitigate CVE-2026-98432.
	// Listeners opt in explicitly via their "mptcp" metadata.
	if v := os.Getenv("GODEBUG"); !strings.Contains(v, "multipathtcp") {
		if v == "" {
			os.Setenv("GODEBUG", "multipathtcp=0")
		} else {
			os.Setenv("GODEBUG", v+",multipathtcp=0")
		}
	}

	log := xlogger.NewLogger()
	logger.SetDefault(log)

	p := &program{}

	if err := svc.Run(p); err != nil {
		logger.Default().Fatal(err)
	}
}
