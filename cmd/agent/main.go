package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"clipboard-sync/cache"
	"clipboard-sync/clipboard"
	"clipboard-sync/device"
	"clipboard-sync/internal/app"
	"clipboard-sync/internal/config"
	"clipboard-sync/internal/logx"
	"clipboard-sync/mq"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return runAgent(nil)
	}
	switch args[0] {
	case "run":
		return runAgent(args[1:])
	case "paste":
		return runPaste(args[1:])
	default:
		return runAgent(args)
	}
}

func runAgent(args []string) error {
	if err := ensureSingleInstance(); err != nil {
		return err
	}
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	configPath := fs.String("config", "configs/config.yaml", "path to config yaml")
	if err := fs.Parse(args); err != nil {
		return err
	}
	agent, cleanup, err := bootstrap(*configPath)
	if err != nil {
		return err
	}
	defer cleanup()

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	if err := agent.Start(ctx); err != nil && err != context.Canceled {
		return err
	}
	return nil
}

// runPaste asks the running agent to write the pending remote clipboard item
// into the local clipboard ("metadata sync + fetch on paste").
func runPaste(args []string) error {
	fs := flag.NewFlagSet("paste", flag.ContinueOnError)
	configPath := fs.String("config", "configs/config.yaml", "path to config yaml")
	command := fs.String("cmd", "paste", "control command: paste | status")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	reply, err := app.SendControl(cfg.ControlAddr, *command)
	if err != nil {
		return err
	}
	fmt.Println(reply)
	if strings.HasPrefix(reply, "error:") {
		return fmt.Errorf("%s", strings.TrimPrefix(reply, "error: "))
	}
	return nil
}

func bootstrap(configPath string) (*app.Agent, func(), error) {
	cfg, err := config.Load(configPath)
	if err != nil {
		return nil, nil, err
	}
	deviceID, err := device.ResolveID(cfg.DeviceID)
	if err != nil {
		return nil, nil, err
	}
	logger := logx.New(cfg.LogLevel)
	// Presenter and clipboard backends log through the slog default logger;
	// without this their debug lines ignore the configured level entirely.
	slog.SetDefault(logger)
	clip, err := clipboard.New(cfg.PollInterval(), cfg.ClipboardFileFormat)
	if err != nil {
		return nil, nil, err
	}
	store, err := cache.New(cfg.CacheDir)
	if err != nil {
		return nil, nil, err
	}
	mqClient, err := mq.New(cfg.NATSURL, logger)
	if err != nil {
		return nil, nil, err
	}
	agent := app.NewAgent(deviceID, cfg, clip, mqClient, store, logger)
	cleanup := func() {
		agent.Close()
	}
	return agent, cleanup, nil
}

func usage() error {
	return fmt.Errorf("usage: agent [run] [-config configs/config.yaml] | agent paste [-cmd paste|status] [-config configs/config.yaml]")
}
