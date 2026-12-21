package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"

	"im-copilot/internal/channel"
	"im-copilot/internal/cliexec"
	"im-copilot/internal/config"
	"im-copilot/internal/demo"
	"im-copilot/internal/engine"
	"im-copilot/internal/executor"
	"im-copilot/internal/llm"
	"im-copilot/internal/notify"
	"im-copilot/internal/sanitize"
	"im-copilot/internal/server"
	"im-copilot/internal/sink"
	"im-copilot/internal/store"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	sub := os.Args[1]
	switch sub {
	case "serve":
		runServe(os.Args[2:])
	case "validate":
		runValidate(os.Args[2:])
	case "doctor":
		runDoctor(os.Args[2:])
	case "demo":
		runDemo(os.Args[2:])
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, "Usage: im-copilot <serve|validate|doctor|demo> [flags]\n")
}

func defaultDataDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".im-copilot")
}

func buildPlugins(cfg *config.Config, runner *cliexec.Runner) (map[string]channel.Adapter, map[string]executor.Plugin, map[string]sink.ReportSink, error) {
	chs := make(map[string]channel.Adapter)
	for id, c := range cfg.Channels {
		if !c.Enabled {
			continue
		}
		switch c.Adapter {
		case "dingtalk-dws":
			chs[id] = channel.NewDingTalk(id, c.Config, runner)
		case "feishu-lark-cli":
			chs[id] = channel.NewFeishu(id, c.Config, runner)
		default:
			return nil, nil, nil, fmt.Errorf("unknown channel adapter %q for %q", c.Adapter, id)
		}
	}

	execs := make(map[string]executor.Plugin)
	for id, e := range cfg.Executors {
		switch e.Adapter {
		case "multica-mcp", "multica-cli":
			execs[id] = executor.NewMultica(e.Adapter, id, e.Config, runner)
		case "orca-cli":
			execs[id] = executor.NewOrca(id, e.Config, runner)
		default:
			return nil, nil, nil, fmt.Errorf("unknown executor adapter %q for %q", e.Adapter, id)
		}
	}

	sinks := make(map[string]sink.ReportSink)
	for id, s := range cfg.ReportSinks {
		if !s.Enabled {
			continue
		}
		switch s.Adapter {
		case "feishu-doc":
			sinks[id] = sink.NewFeishuDoc(id, s.Config, runner)
		case "dingtalk-doc":
			sinks[id] = sink.NewDingTalkDoc(id, s.Config, runner)
		case "gdrive", "shimo-doc", "tencent-doc", "webhook":
			sinks[id] = sink.NewWebhook(s.Adapter, id, s.Config)
		default:
			return nil, nil, nil, fmt.Errorf("unknown report_sink adapter %q for %q", s.Adapter, id)
		}
	}
	return chs, execs, sinks, nil
}

func runValidate(args []string) {
	fs := flag.NewFlagSet("validate", flag.ExitOnError)
	cfgPath := fs.String("config", filepath.Join(defaultDataDir(), "routing.yaml"), "path to routing.yaml")
	listen := fs.String("listen", "127.0.0.1:18890", "loopback listen address")
	_ = fs.Parse(args)

	if err := config.ValidateLoopbackListen(*listen); err != nil {
		fmt.Fprintf(os.Stderr, "FAIL: %v\n", err)
		os.Exit(1)
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "FAIL: %v\n", err)
		os.Exit(1)
	}
	if _, _, _, err := buildPlugins(cfg, cliexec.New()); err != nil {
		fmt.Fprintf(os.Stderr, "FAIL: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("OK: %s valid (%d routes, %d channels, %d executors, %d report_sinks)\n",
		*cfgPath, len(cfg.Routes), len(cfg.Channels), len(cfg.Executors), len(cfg.ReportSinks))
}

func runDoctor(args []string) {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	cfgPath := fs.String("config", filepath.Join(defaultDataDir(), "routing.yaml"), "path to routing.yaml")
	_ = fs.Parse(args)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "FAIL config: %v\n", err)
		os.Exit(1)
	}
	runner := cliexec.New()
	chs, execs, sinks, err := buildPlugins(cfg, runner)
	if err != nil {
		fmt.Fprintf(os.Stderr, "FAIL plugins: %v\n", err)
		os.Exit(1)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out := map[string]any{
		"channels":  map[string]any{},
		"executors": map[string]any{},
		"sinks":     map[string]any{},
		"llm":       llm.NewFromEnv().Health(ctx),
	}
	allOK := true
	for id, ch := range chs {
		h := ch.Health(ctx)
		out["channels"].(map[string]any)[id] = h
		if !h.OK {
			allOK = false
		}
	}
	for id, ex := range execs {
		h := ex.Health(ctx)
		out["executors"].(map[string]any)[id] = h
		if !h.OK {
			allOK = false
		}
	}
	for id, sk := range sinks {
		h := sk.Health(ctx)
		out["sinks"].(map[string]any)[id] = h
		if !h.OK {
			allOK = false
		}
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(out)
	if !allOK {
		os.Exit(1)
	}
}

func runServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	cfgPath := fs.String("config", filepath.Join(defaultDataDir(), "routing.yaml"), "path to routing.yaml")
	dataDir := fs.String("data-dir", defaultDataDir(), "directory for state.db and attachments")
	listen := fs.String("listen", "127.0.0.1:18890", "loopback listen address")
	_ = fs.Parse(args)

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if err := config.ValidateLoopbackListen(*listen); err != nil {
		logger.Error("invalid listen address", "err", err)
		os.Exit(1)
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		logger.Error("load config failed", "err", err)
		os.Exit(1)
	}

	runner := cliexec.New()
	chs, execs, sinks, err := buildPlugins(cfg, runner)
	if err != nil {
		logger.Error("init plugins failed", "err", err)
		os.Exit(1)
	}

	st, err := store.Open(filepath.Join(*dataDir, "state.db"))
	if err != nil {
		logger.Error("open sqlite failed", "err", err)
		os.Exit(1)
	}
	defer func() { _ = st.Close() }()

	scanner := sanitize.New(cfg.SanitizeProfiles)
	eng := engine.New(cfg, st, chs, execs, sinks, llm.NewFromEnv(), scanner, notify.New(true), *dataDir, logger)
	srv, err := server.New(*listen, eng, st, scanner)
	if err != nil {
		logger.Error("init server failed", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	logger.Info("im-copilot started", "listen", "http://"+*listen, "data_dir", *dataDir)
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return eng.Run(gctx) })
	g.Go(func() error { return srv.Start(gctx) })
	if err := g.Wait(); err != nil && ctx.Err() == nil {
		logger.Error("service exited with error", "err", err)
		os.Exit(1)
	}
	logger.Info("im-copilot stopped cleanly")
}

// runDemo starts the console with in-memory fakes and seeded scenarios (no external CLIs needed).
func runDemo(args []string) {
	fs := flag.NewFlagSet("demo", flag.ExitOnError)
	dataDir := fs.String("data-dir", "", "directory for demo.db (default: a fresh temp dir)")
	listen := fs.String("listen", "127.0.0.1:18890", "loopback listen address")
	_ = fs.Parse(args)

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	if *dataDir == "" {
		d, err := os.MkdirTemp("", "im-copilot-demo-")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		*dataDir = d
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	fmt.Printf("IM Copilot demo console: http://%s  (data: %s)\n", *listen, *dataDir)
	fmt.Println(`simulate a group message: curl -XPOST http://` + *listen + `/api/demo/message -d '{"chat_id":"cid_support","user_id":"u_zhang","name":"张三","text":"日志 ERR_UPLOAD_507","mention":false}'`)
	if err := demo.Run(ctx, *listen, *dataDir, logger); err != nil && ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
