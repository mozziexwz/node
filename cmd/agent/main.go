package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/mozziexwz/node/internal/agentupdater"
	"github.com/mozziexwz/node/internal/buildinfo"
	"github.com/mozziexwz/node/internal/executor"
	"github.com/mozziexwz/node/internal/relayfirewall"
	"github.com/mozziexwz/node/internal/relayruntime"
)

func main() {
	showVersion := flag.Bool("version", false, "Print the agent build version")
	capability := flag.String("capability", "executor", "executor, executor-health, relay, relay-recovery, relay-enrollment-check, relay-health, relay-firewall, relay-firewall-cleanup, or agent-updater")
	selfTest := flag.Bool("self-test", false, "Validate local agent-updater binary integrity and exit")
	server := flag.String("server", os.Getenv("MSBOOST_SERVER_URL"), "Control-plane HTTPS origin")
	state := flag.String("state-dir", "/var/lib/msboost-agent", "Relay runtime state directory")
	gost := flag.String("gost-binary", "/usr/local/bin/gost", "Pinned local GOST v3 binary for relay capability")
	offlinePolicy := flag.String("offline-policy", "keep_last", "Relay offline policy: keep_last (only supported mode)")
	recoveryAction := flag.String("recovery-action", "", "Local root recovery: snapshot or adopt")
	recoveryFile := flag.String("recovery-file", "", "Private snapshot output or trusted plan input file (never put tokens in arguments)")
	healthInvocation := flag.String("health-invocation", "", "Expected systemd InvocationID for a fresh authenticated sync")
	flag.Parse()
	// A stray word (e.g. "relay" without --capability) would otherwise run
	// the default executor role; refuse anything but flags.
	if flag.NArg() != 0 {
		log.Fatal("unexpected argument " + strconv.Quote(flag.Arg(0)) + "; use --capability and other flags only")
	}
	// The same panel with or without a trailing slash is one origin; the
	// relay state and health check compare it literally.
	*server = strings.TrimRight(*server, "/")
	if *showVersion {
		fmt.Println(buildinfo.Version)
		return
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var err error
	switch *capability {
	case "relay-firewall", "relay-firewall-cleanup":
		err = relayfirewall.Run(ctx, *capability == "relay-firewall-cleanup")
	case "agent-updater":
		if *selfTest {
			err = agentupdater.SelfTest(buildinfo.Version)
		} else {
			err = agentupdater.Run(ctx)
		}
	case "relay-enrollment-check":
		err = relayruntime.CheckRelayEnrollment(ctx, *server, os.Getenv("MSBOOST_RELAY_ENROLLMENT_TOKEN"))
	case "relay-health":
		err = relayruntime.CheckRelayHealth(*state, *healthInvocation, *server)
	case "executor-health":
		err = executor.CheckExecutorHealth(*state, *healthInvocation, *server)
	case "relay-recovery":
		err = relayruntime.RunV2RecoveryClient(ctx, *state, *recoveryAction, *recoveryFile)
	case "executor":
		e := executor.NewEngine()
		e.GostAMD64URL = os.Getenv("GOST_AMD64_URL")
		e.GostAMD64SHA256 = os.Getenv("GOST_AMD64_SHA256")
		e.GostARM64URL = os.Getenv("GOST_ARM64_URL")
		e.GostARM64SHA256 = os.Getenv("GOST_ARM64_SHA256")
		// Extracted-binary digests let a relay reuse its cached GOST; empty
		// keeps the download-then-check flow.
		e.GostAMD64BinSHA256 = os.Getenv("GOST_AMD64_BIN_SHA256")
		e.GostARM64BinSHA256 = os.Getenv("GOST_ARM64_BIN_SHA256")
		e.GostCache = executor.NewGostCache(executor.GostCacheDir())
		// An explicit but invalid slot count stops the service at start.
		slots, slotErr := executor.ParseExecutorSlots(os.Getenv("MSBOOST_EXECUTOR_SLOTS"))
		if slotErr != nil {
			log.Fatal(slotErr)
		}
		err = executor.RunWithOptions(ctx, *server, os.Getenv("MSBOOST_EXECUTOR_TOKEN"), e, executor.RunOptions{
			Slots:             slots,
			HealthPath:        os.Getenv("MSBOOST_EXECUTOR_HEALTH"),
			UpdaterSocket:     os.Getenv("MSBOOST_AGENT_UPDATER_SOCKET"),
			UpdaterStatusPath: os.Getenv("MSBOOST_AGENT_UPDATER_STATUS"),
		})
	case "relay":
		err = relayruntime.Run(ctx, relayruntime.Config{
			ServerURL:          *server,
			EnrollmentToken:    os.Getenv("MSBOOST_RELAY_ENROLLMENT_TOKEN"),
			StateDir:           *state,
			GostBinary:         *gost,
			OfflinePolicy:      *offlinePolicy,
			Version:            buildinfo.Version,
			FirewallStatusPath: os.Getenv("MSBOOST_RELAY_FIREWALL_STATUS"),
			UpdaterSocket:      os.Getenv("MSBOOST_AGENT_UPDATER_SOCKET"),
			UpdaterStatusPath:  os.Getenv("MSBOOST_AGENT_UPDATER_STATUS"),
		})
	default:
		log.Fatal("unsupported capability; use --help for supported local roles")
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Fatal(err)
	}
}
