// Command infrasible-agent is a Linux-only unattended host monitoring daemon.
// It exposes no HTTP management listener; operator maintenance uses local CLI
// commands over an existing authorized SSH/Ansible connection.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/gemvc/infrasible-agent/internal/agent"
	"github.com/gemvc/infrasible-agent/internal/config"
	"github.com/gemvc/infrasible-agent/internal/storage"
)

// usage returns the canonical CLI usage error for unknown or missing commands.
func usage() error {
	return errors.New("usage: infrasible-agent run|version [--json]|config validate|health status|storage status|storage cleanup --dry-run|storage cleanup --safe|history [--range=15m|1h|6h|24h|7d|30d] [--config=PATH]")
}

// run enforces the Linux-only gate then delegates to dispatch.
func run(args []string) error {
	if runtime.GOOS != "linux" {
		return errors.New("Linux only")
	}
	return dispatch(args)
}

// dispatch parses --config and executes one operator or daemon command.
func dispatch(args []string) error {
	configPath := "/etc/infrasible-agent/config.json"
	kept := make([]string, 0, len(args))
	for _, arg := range args {
		if strings.HasPrefix(arg, "--config=") {
			configPath = strings.TrimPrefix(arg, "--config=")
		} else {
			kept = append(kept, arg)
		}
	}
	args = kept
	if len(args) == 0 {
		return usage()
	}
	if args[0] == "version" {
		if len(args) == 1 {
			fmt.Println(agentVersion)
			return nil
		}
		if len(args) == 2 && args[1] == "--json" {
			return json.NewEncoder(os.Stdout).Encode(map[string]any{
				"agent_version":  agentVersion,
				"protocol_major": protocolMajor,
				"protocol_minor": protocolMinor,
				"schema_version": "2.0",
				"os":             runtime.GOOS,
				"arch":           runtime.GOARCH,
				"capabilities":   []string{"daemon", "live", "history", "sqlite"},
			})
		}
		return usage()
	}
	c, e := config.Load(configPath)
	if e != nil {
		return e
	}
	if len(args) == 2 && args[0] == "config" && args[1] == "validate" {
		return json.NewEncoder(os.Stdout).Encode(map[string]any{
			"valid":            true,
			"config_version":   c.ConfigVersion,
			"enabled_families": c.EnabledFamilies,
			"restart_required": true,
			"message":          config.RestartRequiredMessage,
		})
	}
	if c.DataPath == "" {
		return errors.New("missing storage path")
	}
	if len(args) == 1 && args[0] == "run" {
		s, e := storage.Open(c.DataPath)
		if e != nil {
			return e
		}
		defer s.Close()
		log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer stop()
		a, e := agent.New(c, s, log, agentVersion)
		if e != nil {
			return e
		}
		return a.Run(ctx)
	}
	if len(args) == 2 && args[0] == "health" && args[1] == "status" {
		s, e := storage.OpenExisting(c.DataPath)
		if e != nil {
			return e
		}
		defer s.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		h, e := s.Health(ctx, time.Now())
		if e != nil {
			return e
		}
		return json.NewEncoder(os.Stdout).Encode(h)
	}
	if len(args) >= 2 && args[0] == "storage" {
		s, e := storage.OpenExisting(c.DataPath)
		if e != nil {
			return e
		}
		defer s.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		switch {
		case len(args) == 2 && args[1] == "status":
			st, e := s.Status(ctx, time.Now())
			if e != nil {
				return e
			}
			return json.NewEncoder(os.Stdout).Encode(st)
		case len(args) == 3 && args[1] == "cleanup" && (args[2] == "--dry-run" || args[2] == "--safe"):
			result, e := s.Cleanup(ctx, time.Now(), args[2] == "--dry-run", 500)
			if e != nil {
				return e
			}
			return json.NewEncoder(os.Stdout).Encode(result)
		}
	}
	if len(args) >= 1 && args[0] == "history" {
		rangeKey := "24h"
		for _, a := range args[1:] {
			if strings.HasPrefix(a, "--range=") {
				rangeKey = strings.TrimPrefix(a, "--range=")
			} else {
				return usage()
			}
		}
		s, e := storage.OpenExisting(c.DataPath)
		if e != nil {
			return e
		}
		defer s.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		res, e := s.History(ctx, rangeKey, time.Now())
		if e != nil {
			return e
		}
		return json.NewEncoder(os.Stdout).Encode(res)
	}
	return usage()
}

// main exits non-zero when any CLI or daemon command fails.
func main() {
	if e := run(os.Args[1:]); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
