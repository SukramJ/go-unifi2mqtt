// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

// Command unifi2mqtt is the UniFi Network → MQTT bridge daemon.
//
// It talks to a local UniFi console (UDM / UCG / UniFi OS Server /
// software controller) through the official Network Integration API
// and — where the official surface has gaps — the classic controller
// API, and republishes sites, devices, clients and health data to an
// MQTT broker with optional Home Assistant auto-discovery.
//
// It publishes under the mqtt-smarthome 2.0 topic convention
// (openccu-loom ADR 0083): `<name>/connected`, `<name>/info`,
// `<name>/status/…`, `<name>/set/…` and `<name>/maintenance/…`, with
// MQTT_TOPIC as the instance name.
//
// `--once` skips all of that and just reports the site inventory, which
// is the fastest way to check credentials and filters against a real
// console.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/SukramJ/go-bridgeui/diagreport"
	"golang.org/x/sync/errgroup"

	hapub "sukramj.dev/go-hamqtt/publisher"
	mqtt "sukramj.dev/go-mqtt"

	"github.com/SukramJ/go-unifi2mqtt/internal/config"
	"github.com/SukramJ/go-unifi2mqtt/internal/coordinator"
	"github.com/SukramJ/go-unifi2mqtt/internal/diag"
	"github.com/SukramJ/go-unifi2mqtt/internal/model"
	"github.com/SukramJ/go-unifi2mqtt/internal/state"
	"github.com/SukramJ/go-unifi2mqtt/internal/unifi"
	"github.com/SukramJ/go-unifi2mqtt/internal/unifi/classic"
	"github.com/SukramJ/go-unifi2mqtt/internal/unifi/integration"
	"github.com/SukramJ/go-unifi2mqtt/internal/version"
	"github.com/SukramJ/go-unifi2mqtt/internal/web"
)

// minAppVersion is the UniFi Network version this project is verified
// against. Older consoles are not refused — the Integration API may
// well work — but the operator is told they are off the tested path
// (CONCEPT.md §13).
const (
	minAppMajor = 10
	minAppMinor = 5
)

const (
	// keepAlive is the MQTT keep-alive interval.
	keepAlive = 60 * time.Second
	// shutdownTimeout bounds the graceful disconnect so a hung broker
	// cannot hold up a systemd stop.
	shutdownTimeout = 3 * time.Second
)

func main() {
	configPath := flag.String("config", "",
		"explicit config.yaml path (defaults to the standard search order)")
	once := flag.Bool("once", false,
		"connect, print the site inventory and exit (diagnostics)")
	showVersion := flag.Bool("version", false, "print build info and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(version.String())
		return
	}

	// One level for the whole process, so DEBUG and the maintenance
	// topic's `loglevel` move the same handler. It governs the console
	// only: the capture keeps every debug record for the diagnostic
	// reports, whatever the level. The redactor masks attributes keyed
	// like secrets and every known secret value (the API key, the
	// passwords) — on the console and in the reports alike.
	level := new(slog.LevelVar)
	redactor := diagreport.NewRedactor()
	redactor.AddSecretKey(diag.SecretKeys...)
	console := slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level, ReplaceAttr: redactAttr(redactor)})
	capture := diagreport.NewCapture(console, diagreport.CaptureOptions{Redactor: redactor})
	logger := slog.New(capture)
	slog.SetDefault(logger)
	logger.Info("unifi2mqtt.boot", slog.String("build", version.String()))

	if err := run(*configPath, *once, logger, level, capture); fatalErr(err) {
		logger.Error("unifi2mqtt.fatal", slog.String("err", err.Error()))
		os.Exit(1)
	}
}

// fatalErr reports whether err is a genuine failure rather than the
// normal outcome of a cancelled run context. A SIGINT/SIGTERM landing
// during startup surfaces as context.Canceled; exiting 1 for that would
// make systemd record a clean `systemctl stop` as a unit failure.
func fatalErr(err error) bool {
	return err != nil && !errors.Is(err, context.Canceled)
}

// supervisedEnv is this daemon's explicit answer to "does something
// restart me after a clean exit": 1/true or 0/false; unset leaves it to
// [hapub.DetectSupervised]'s detection (Kubernetes, a container). A
// systemd unit with Restart=always sets it. Only a supervised daemon honours
// `<name>/maintenance/set/restart`.
const supervisedEnv = config.EnvPrefix + "SUPERVISED"

// run is the testable entry point: a non-nil error on any startup or
// runtime failure, nil on clean shutdown.
//
// A daemon run (not --once) keeps diagnostic reports: one for the start,
// whose steps are the config, the console, the site and the broker, and
// those the coordinator and the classic layer cut later.
func run(configPath string, once bool, logger *slog.Logger, level *slog.LevelVar, capture *diagreport.Capture) (err error) {
	var cfgRef atomic.Pointer[config.Config]
	var consoleVersion atomic.Value
	consoleVersion.Store("")
	var reports *diagreport.Store
	// heads carries each kept report's head to `<name>/maintenance/report`
	// once the broker is up, without holding up the operation.
	var heads *diagreport.Heads
	if !once {
		heads = diagreport.NewHeads()
		heads.Logger = logger
		reports = openReports(logger, capture, &cfgRef, func() string { v, _ := consoleVersion.Load().(string); return v }, heads.Offer)
	}
	startup := beginStartup(reports)
	startup.Identify("config", diag.Machine()...)
	defer func() { startup.Finish(err) }()

	// A --once run never opens a broker connection, so demanding
	// MQTT_SERVER would only push operators towards a placeholder that
	// later gets forgotten in a real config.
	var opts []config.Option
	if once {
		opts = append(opts, config.WithoutMQTT())
	}
	step := startup.Step(diag.StepConfig)
	cfg, err := loadConfig(configPath, logger, opts...)
	if cfg != nil {
		// Also one that was refused: the error quotes its values.
		capture.Redactor().AddSecret(diag.Secrets(cfg)...)
		startup.Identify("config", diag.Identifiers(cfg)...)
	}
	step.End(err)
	if err != nil {
		return err
	}
	cfgRef.Store(cfg)
	if cfg.Debug {
		level.Set(slog.LevelDebug)
	}
	for _, w := range cfg.Warnings() {
		logger.Warn("unifi2mqtt.config_warning", slog.String("note", w))
	}
	// Built before the console is even contacted, so a wrong MQTT_TLS_CA
	// stops the daemon with the file named instead of surfacing as a
	// handshake failure on every reconnect.
	var mqttTLS *tls.Config
	if !once {
		step = startup.Step(diag.StepMQTTTLS)
		mqttTLS, err = mqttTLSConfig(cfg)
		step.End(err)
		if err != nil {
			return err
		}
	}

	sigCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()
	// The graceful shutdown path, reachable from a signal and from the
	// maintenance restart alike: cancelling it ends the bridge, whose
	// deferred disconnect writes `<name>/connected` 0, and run returns
	// nil — exit 0, for the supervisor to restart.
	ctx, cancel := context.WithCancel(sigCtx)
	defer cancel()

	// The console's records name it, so its reports find them.
	consoleLog := logger.With(slog.String("subject", diag.Subject))
	dial := connect
	if !once {
		dial = connectWaiting
	}
	client, site, info, err := dial(ctx, cfg, consoleLog, startup)
	if err != nil {
		return err
	}
	consoleVersion.Store(info.ApplicationVersion)
	startup.Identify("site", diag.SiteIdentifiers(site.ID, site.Name, site.Internal)...)
	if untested, verified := versionUntested(info.ApplicationVersion); untested {
		startup.Finding(diagreport.Finding{
			Check: diag.CheckVersion, Result: diagreport.FindingWarn,
			Detail: "UniFi Network " + info.ApplicationVersion + " is older than " + verified + ", the version this bridge is verified against",
		})
	} else {
		startup.Finding(diagreport.Finding{Check: diag.CheckVersion, Result: diagreport.FindingOK})
	}

	// The facade combines the official client with the optional classic
	// one, so nothing below needs to know which surface answers a call.
	// Its switches become the classic layer's connection reports, and its
	// login the start report's finding.
	classicAttempts := &diag.Attempts{Store: reports, FailAfter: 1}
	ids := append(diag.Identifiers(cfg), diag.SiteIdentifiers(site.ID, site.Name, site.Internal)...)
	observe := func(c unifi.Capability, cerr error) {
		step := string(c)
		if c == unifi.CapLogin {
			step = diag.StepClassicLogin
			finding := diagreport.Finding{Check: diag.CheckClassic, Result: diagreport.FindingOK}
			if cerr != nil {
				finding = diagreport.Finding{
					Check: diag.CheckClassic, Result: diagreport.FindingWarn, Detail: cerr.Error(),
					Attrs: []diagreport.Attr{{Key: "code", Value: string(diag.ClassicCode(cerr))}},
				}
			}
			startup.Finding(finding)
		}
		if reports != nil {
			classicAttempts.Attempt(diag.Attempt{Subject: diag.ClassicSubject, Step: step, Quiet: true, Identifiers: ids})(cerr)
		}
	}
	facade, err := buildFacade(ctx, cfg, client, site, logger.With(slog.String("subject", diag.ClassicSubject)), observe, capture.Redactor().AddRotatingSecret)
	if err != nil {
		return err
	}

	if once {
		return inventory(ctx, client, cfg, site, logger)
	}
	// Refused before anything is published: a site spelled like a
	// reserved item would share a level with `bridge` or a function.
	step = startup.Step(diag.StepTopics)
	err = coordinator.CheckTopics(cfg.MQTTTopic, site)
	step.End(err)
	if err != nil {
		return err
	}
	return bridge(ctx, cfg, mqttTLS, facade, facade, site, info, logger, maintenance{
		setLogLevel: hapub.LevelVarSetter(level),
		supervised:  hapub.DetectSupervised(supervisedEnv),
		shutdown:    cancel,
	}, diagnostics{reports: reports, heads: heads, startup: startup, ids: diag.Identifiers(cfg)})
}

// diagnostics is what the bridge hands on of the diagnostic reports: the
// store, the start report it finishes once the broker answers, and the
// configuration's identifiers.
type diagnostics struct {
	reports *diagreport.Store
	heads   *diagreport.Heads
	startup *diagreport.Recorder
	ids     []string
}

// beginStartup opens the start report; without a store (--once) it is
// nil, and a nil recorder records nothing.
func beginStartup(reports *diagreport.Store) *diagreport.Recorder {
	if reports == nil {
		return nil
	}
	return reports.Begin(diagreport.KindStartup, diagreport.Begin{Trigger: "start", Global: true})
}

// maintenance is what the mqtt-smarthome maintenance topics act on: the
// daemon's real log level, the supervisor question, and its real
// graceful shutdown.
type maintenance struct {
	setLogLevel func(slog.Level)
	supervised  func() bool
	shutdown    func()
}

// connect builds the console client, probes the API and resolves the
// configured site.
func connect(
	ctx context.Context,
	cfg *config.Config,
	logger *slog.Logger,
	startup *diagreport.Recorder,
) (*integration.Client, model.Site, model.ControllerInfo, error) {
	tr, err := unifi.NewTransport(unifi.TransportConfig{
		BaseURL:   cfg.BaseURL(),
		Timeout:   cfg.HTTPTimeoutDuration(),
		Retries:   cfg.HTTPRetries,
		VerifyTLS: cfg.VerifyTLS,
		CAFile:    cfg.CAFile,
		Logger:    logger,
	})
	if err != nil {
		return nil, model.Site{}, model.ControllerInfo{}, fmt.Errorf("%w: %w", errConsoleSetup, err)
	}

	client := integration.New(integration.Config{
		Transport: tr,
		APIKey:    cfg.APIKey.Reveal(),
		Logger:    logger,
	})

	step := startup.Step(diag.StepConsole)
	info, err := client.Probe(ctx)
	step.End(err)
	if err != nil {
		return nil, model.Site{}, model.ControllerInfo{}, fmt.Errorf("unifi2mqtt: connect to %s: %w", cfg.BaseURL(), err)
	}
	logger.Info("unifi2mqtt.console",
		slog.String("host", cfg.Host),
		slog.String("application_version", info.ApplicationVersion))
	warnOldVersion(info.ApplicationVersion, logger)

	step = startup.Step(diag.StepSite)
	site, err := client.ResolveSite(ctx, cfg.Site)
	step.End(err)
	if err != nil {
		return nil, model.Site{}, model.ControllerInfo{}, err
	}
	logger.Info("unifi2mqtt.site",
		slog.String("name", site.Name),
		slog.String("reference", site.Internal),
		slog.String("id", site.ID))

	return client, site, info, nil
}

// connectWaiting is [connect] for the daemon: a console that is away, still
// booting or busy is tried again with bounded backoff (CONCEPT.md §1). Only
// what waiting does not change ends the start: refused credentials, a client
// that cannot be built, a site the console does not have, and the end of ctx.
// The first failure ends the start report, whose step then names the reason.
func connectWaiting(
	ctx context.Context,
	cfg *config.Config,
	logger *slog.Logger,
	startup *diagreport.Recorder,
) (*integration.Client, model.Site, model.ControllerInfo, error) {
	backoff := time.Second
	for {
		client, site, info, err := connect(ctx, cfg, logger, startup)
		if err == nil || !waitFor(err) {
			return client, site, info, err
		}
		if ctx.Err() != nil {
			return nil, model.Site{}, model.ControllerInfo{}, ctx.Err()
		}
		startup.Finish(err)
		logger.Warn("unifi2mqtt.console_start_retry",
			slog.String("err", err.Error()), slog.Duration("retry_in", backoff))
		select {
		case <-ctx.Done():
			return nil, model.Site{}, model.ControllerInfo{}, ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, time.Minute)
	}
}

// errConsoleSetup marks a client that cannot be built from the configuration,
// such as one with an unusable CA file.
var errConsoleSetup = errors.New("unifi2mqtt: console client")

// waitFor reports whether the console may answer differently later.
func waitFor(err error) bool {
	for _, final := range []error{errConsoleSetup, unifi.ErrUnauthorized, unifi.ErrForbidden, unifi.ErrSiteNotFound, context.Canceled} {
		if errors.Is(err, final) {
			return false
		}
	}
	return true
}

// bridge runs the daemon proper: it opens the broker session, wires the
// availability topic to the MQTT will, and hands both transports to the
// coordinator.
func bridge(
	ctx context.Context,
	cfg *config.Config,
	tlsConfig *tls.Config,
	source coordinator.Source,
	caps coordinator.Capabilities,
	site model.Site,
	info model.ControllerInfo,
	logger *slog.Logger,
	mnt maintenance,
	dg diagnostics,
) error {
	// The coordinator owns the topic layout, so it also decides where
	// availability lives — main only needs the string to build the will.
	// The store is only allocated with the web UI: without it the daemon
	// stays a pure MQTT bridge and keeps no second copy of every device.
	var store *state.Store
	if cfg.WebEnable {
		store = state.New(time.Now())
	}

	// The MQTT client is built after the coordinator (it needs the will
	// topic the coordinator owns), so the subscriber is handed over with
	// SetSubscriber once it exists.
	c := coordinator.New(coordinator.Deps{
		Cfg:          cfg,
		Site:         site,
		Source:       source,
		Capabilities: caps,
		Store:        store,
		Info:         info,
		Logger:       logger,
		SetLogLevel:  mnt.setLogLevel,
		Supervised:   mnt.supervised,
		Shutdown:     mnt.shutdown,
		Reports:      dg.reports,
		Identifiers:  dg.ids,
		Heads:        dg.heads,
		SiteDevice:   web.SiteID(site),
	})
	// The Last Will is part of CONNECT, so the client needs it before it
	// exists — and the will is the discovery runtime's own statement, so
	// the coordinator (which owns the topic layout the runtime derives
	// it from) is built first. Every field is copied rather than
	// respelled: a will on a topic no published entity references would
	// leave every entity available after a crash, showing the last value
	// it ever saw.
	will, err := c.Will()
	if err != nil {
		return fmt.Errorf("unifi2mqtt: mqtt will: %w", err)
	}
	defer c.Close()

	mqttClient := mqtt.NewTCPClient(mqtt.TCPConfig{
		BrokerURL:  cfg.MQTTBrokerURL(),
		ClientID:   cfg.ClientID(),
		Username:   cfg.MQTTLogin,
		Password:   cfg.MQTTPassword.Reveal(),
		KeepAlive:  keepAlive,
		CleanStart: true,
		// The will covers ungraceful death with `<name>/connected` 0; the
		// OnConnect hook below publishes the current level, and the
		// shutdown path re-publishes 0 because a clean DISCONNECT
		// suppresses the will. Without the announce, one network blip
		// would leave the retained topic stuck at 0 for the rest of the
		// run.
		Will:      bridgeWill(will),
		TLSConfig: tlsConfig,
		Logger:    logger,
	})

	// The circuit breaker addresses the case the reconnect loop cannot
	// see: TCP up, but the broker stopped acknowledging. Without it
	// every publish would block for the full ack timeout, and a poll
	// cycle publishing hundreds of topics would stall for minutes.
	breaker := mqtt.NewBreaker(mqttClient, mqtt.BreakerConfig{
		OnStateChange: func(from, to mqtt.BreakerState) {
			logger.Warn("unifi2mqtt.mqtt_breaker_state",
				slog.String("from", from.String()),
				slog.String("to", to.String()))
		},
	})
	// Must happen before Start: the lifecycle calls OnConnect from
	// inside its first connect, and that hook publishes.
	c.SetPublisher(breaker)
	// The bridge availability marker goes around the breaker. On a
	// reconnect the lifecycle's first OnConnect callback resets the
	// breaker (newMQTTLifecycle), so the `connected` announcement that
	// follows no longer meets a circuit the drop opened. The direct path
	// stays for what the reset does not cover: a marker publish racing the
	// reconnect while publishes cut off by the drop (ErrConnectionLost,
	// ErrAckTimeout, which the breaker still counts) are reopening the
	// circuit, and the shutdown path, where a graceful DISCONNECT
	// suppresses the will, so a marker the breaker refused would leave a
	// retained 2 standing forever. Under `availability_mode: "all"` one
	// lost marker greys out the whole fleet, and nothing retries it.
	c.SetDirectPublisher(mqttClient)
	// Subscriptions go to the client directly rather than through the
	// breaker: they are startup-path calls with their own SUBACK-bounded
	// wait, and must not be rejected during a publish-side brownout.
	c.SetSubscriber(mqttClient)

	lifecycle := newMQTTLifecycle(mqttClient, breaker)
	lifecycle.OnConnect(c.OnConnect)

	// Lifecycle.Start makes exactly one connect attempt and reports its
	// outcome, so a broker that is still booting — the power-outage
	// case, where the daemon and the broker start together — has to be
	// retried here rather than treated as a fatal configuration error.
	// The zero RetryConfig is 1s growing to 30s and keeps trying until
	// ctx is done, which is what a daemon wants.
	step := dg.startup.Step(diag.StepMQTT)
	err = mqtt.ConnectWithRetry(ctx, lifecycle, mqtt.RetryConfig{Logger: logger})
	step.End(err)
	if err != nil {
		return fmt.Errorf("unifi2mqtt: mqtt start: %w", err)
	}
	// The start is done once the broker answers; the coordinator's polls
	// report on their own.
	dg.startup.Finish(nil)
	logger.Info("unifi2mqtt.mqtt_connected",
		slog.String("broker", cfg.MQTTBrokerURL()),
		slog.String("client_id", cfg.ClientID()),
		slog.String("name", cfg.MQTTTopic),
		slog.Bool("maintenance", cfg.MQTTMaintenance))

	//nolint:contextcheck // disconnect deliberately uses a fresh context;
	// the run context is already cancelled when this defer fires.
	defer disconnect(c, lifecycle, logger)

	if !cfg.WebEnable {
		return c.Run(ctx)
	}

	// Run the bridge and the web server together: either returning — a
	// fatal coordinator error or a failed bind — cancels the other
	// through the shared context.
	wd := web.Diagnostics{Reports: dg.reports}
	if dg.reports != nil {
		wd.Onboarding = c.Onboarding(web.SiteID(site))
	}
	srv := web.New(cfg, store, logger, wd)

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return c.Run(gctx) })
	g.Go(func() error { return srv.Run(gctx) })

	if err := g.Wait(); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// disconnect writes `<name>/connected` 0 and closes the broker session.
//
// It deliberately builds a fresh context instead of taking the run
// context: by the time this runs the run context is already cancelled,
// so reusing it would abort both calls before they reach the broker and
// leave the retained `<name>/connected` stuck at its last level until
// the keep-alive expires. The fresh context is bounded so a hung broker
// cannot hold up a systemd stop either.
func disconnect(c *coordinator.Coordinator, lc *mqtt.Lifecycle, logger *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	c.AnnounceOffline(ctx)
	if err := lc.Stop(ctx); err != nil {
		logger.Debug("unifi2mqtt.mqtt_stop", slog.String("err", err.Error()))
	}
}

// buildFacade assembles the console client. The classic layer is opt-in
// and, when it fails to log in, degrades to "those capabilities are
// unavailable for now" rather than stopping the daemon — that isolation is the
// reason the split exists at all (CONCEPT.md §2.3).
func buildFacade(
	ctx context.Context,
	cfg *config.Config,
	client *integration.Client,
	site model.Site,
	logger *slog.Logger,
	observe func(unifi.Capability, error),
	onSecret func(values ...string),
) (*unifi.Facade, error) {
	var classicClient *classic.Client
	if cfg.ClassicEnable {
		tr, err := unifi.NewTransport(unifi.TransportConfig{
			BaseURL:   cfg.BaseURL(),
			Timeout:   cfg.HTTPTimeoutDuration(),
			Retries:   cfg.HTTPRetries,
			VerifyTLS: cfg.VerifyTLS,
			CAFile:    cfg.CAFile,
			Logger:    logger,
		})
		if err != nil {
			return nil, err
		}
		classicClient, err = classic.New(classic.Config{
			Transport: tr,
			BaseURL:   cfg.BaseURL(),
			Username:  cfg.ClassicUsername,
			Password:  cfg.ClassicPassword.Reveal(),
			Logger:    logger,
			OnSecret:  onSecret,
		})
		if err != nil {
			return nil, err
		}
	}

	facadeCfg := unifi.FacadeConfig{
		Integration: client,
		// The classic API addresses sites by the controller's own
		// reference ("default"), not the Integration API's UUID.
		SiteRef: site.Internal,
		Logger:  logger,
		Observe: observe,
	}
	if classicClient != nil {
		facadeCfg.Classic = classicClient
	}

	facade := unifi.NewFacade(facadeCfg)
	if cfg.ClassicEnable {
		facade.StartClassic(ctx)
	}
	return facade, nil
}

// inventory reads everything the Integration API offers for the site
// and summarises it: what `--once` prints, and the operator's "is my
// configuration right?" check.
func inventory(
	ctx context.Context,
	client *integration.Client,
	cfg *config.Config,
	site model.Site,
	logger *slog.Logger,
) error {
	// The detail-aware call: the device list alone carries no uplink,
	// ports or radios, so a plain Devices() here would report every
	// device as having no uplink.
	devices, err := client.DevicesWithDetails(ctx, site.ID)
	if err != nil {
		return err
	}

	networks, err := client.Networks(ctx, site.ID)
	if err != nil {
		return err
	}
	wlans, err := client.WLANs(ctx, site.ID)
	if err != nil {
		return err
	}
	clients, err := client.Clients(ctx, site.ID)
	if err != nil {
		return err
	}

	logger.Info("unifi2mqtt.inventory",
		slog.Int("devices", len(devices)),
		slog.Int("clients", len(clients)),
		slog.Int("networks", len(networks)),
		slog.Int("wlans", len(wlans)))

	printDevices(devices)
	printNetworks(networks, wlans)
	printClients(clients, networks, cfg)
	return nil
}

func printDevices(devices []model.Device) {
	fmt.Printf("\nDEVICES (%d)\n", len(devices))
	for i := range devices {
		d := &devices[i]
		uplink := "—"
		if !d.UplinkMAC.IsZero() {
			uplink = d.UplinkMAC.Colon()
		}
		fmt.Printf("  %-18s %-20s %-16s %-10s fw %-10s uplink %s\n",
			d.MAC.Colon(), truncate(d.Name, 20), d.Model, d.State, d.Firmware, uplink)
	}
}

func printNetworks(networks []model.Network, wlans []model.WLAN) {
	fmt.Printf("\nNETWORKS (%d)\n", len(networks))
	for i := range networks {
		n := &networks[i]
		subnets := make([]string, 0, len(n.Subnets))
		for _, s := range n.Subnets {
			subnets = append(subnets, s.String())
		}
		if len(subnets) == 0 {
			subnets = append(subnets, "—")
		}
		fmt.Printf("  vlan %-5d %-20s %-10s %s\n",
			n.VLAN, truncate(n.Name, 20), n.Management, strings.Join(subnets, ", "))
	}

	fmt.Printf("\nWLANS (%d)\n", len(wlans))
	for _, w := range wlans {
		enabled := "disabled"
		if w.Enabled {
			enabled = "enabled"
		}
		fmt.Printf("  %-24s %s\n", truncate(w.Name, 24), enabled)
	}
}

// printClients also reports which network and VLAN each client falls
// into, which is what the CLIENTS network and VLAN filters go by.
func printClients(clients []model.Client, networks []model.Network, cfg *config.Config) {
	fmt.Printf("\nCLIENTS (%d)\n", len(clients))

	byNetwork := map[string]int{}
	sort.Slice(clients, func(i, j int) bool { return clients[i].Key() < clients[j].Key() })

	for i := range clients {
		c := &clients[i]
		netName, vlan := "—", "—"
		if n, ok := model.ResolveNetwork(c.IP, networks); ok {
			netName, vlan = n.Name, strconv.Itoa(n.VLAN)
			byNetwork[n.Name]++
		} else {
			byNetwork["(unmapped)"]++
		}

		id := c.MAC.Colon()
		if id == "" {
			id = truncate(c.ID, 18)
		}
		guest := ""
		if c.IsGuest {
			guest = " guest"
		}
		fmt.Printf("  %-18s %-20s %-9s %-15s vlan %-5s %s%s\n",
			id, truncate(c.Name, 20), c.Type, addr(c.IP), vlan, netName, guest)
	}

	fmt.Printf("\nCLIENTS BY NETWORK\n")
	names := make([]string, 0, len(byNetwork))
	for n := range byNetwork {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Printf("  %-24s %d\n", n, byNetwork[n])
	}

	if !cfg.Clients.Enable {
		fmt.Printf("\n  CLIENTS.ENABLE is off — no client would be published.\n")
	}
}

// warnOldVersion compares the console's application version against the
// floor this project is verified against. It only warns: an older
// console may work fine, it is simply untested, and refusing to start
// would be a worse answer than saying so.
func warnOldVersion(v string, logger *slog.Logger) {
	if _, _, ok := parseMajorMinor(v); !ok {
		logger.Debug("unifi2mqtt.version_unparsed", slog.String("application_version", v))
		return
	}
	if untested, _ := versionUntested(v); !untested {
		return
	}
	logger.Warn("unifi2mqtt.console_version_untested",
		slog.String("application_version", v),
		slog.String("verified_against", fmt.Sprintf("%d.%d+", minAppMajor, minAppMinor)),
		slog.String("note", "the Integration API may still work; report anything that does not"))
}

// versionUntested reports whether v parses and is older than the
// verified floor, and names the floor.
func versionUntested(v string) (untested bool, verified string) {
	verified = fmt.Sprintf("%d.%d", minAppMajor, minAppMinor)
	major, minor, ok := parseMajorMinor(v)
	if !ok {
		return false, verified
	}
	return major < minAppMajor || (major == minAppMajor && minor < minAppMinor), verified
}

func parseMajorMinor(v string) (major, minor int, ok bool) {
	parts := strings.SplitN(strings.TrimSpace(v), ".", 3)
	if len(parts) < 2 {
		return 0, 0, false
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, 0, false
	}
	minor, err = strconv.Atoi(parts[1])
	if err != nil {
		return 0, 0, false
	}
	return major, minor, true
}

// loadConfig finds and parses the daemon's YAML config. An explicit
// --config flag overrides the standard search order.
//
// A missing file is not fatal: the Home Assistant add-on and env-only
// `docker run` deployments drive every setting through UNIFI_* and ship
// no file at all. Validation still enforces the required values; what it
// refuses is returned with the error, see [config.Load].
func loadConfig(explicit string, logger *slog.Logger, opts ...config.Option) (*config.Config, error) {
	env := config.OSEnv{}
	path := explicit
	if path == "" {
		if located, ok := config.Locate(env); ok {
			path = located
		}
	}
	if path == "" {
		cfg, err := config.Load(strings.NewReader(""), env, opts...)
		if err != nil {
			return cfg, err
		}
		logger.Info("unifi2mqtt.config_loaded", slog.String("path", "(environment only)"))
		return cfg, nil
	}
	logger.Info("unifi2mqtt.config_loaded", slog.String("path", path))
	return config.LoadFile(path, env, opts...)
}

// addr renders an address for the inventory table. netip prints an
// unset address as "invalid IP", which reads like a malformed value
// rather than "the console reported none".
func addr(a netip.Addr) string {
	if !a.IsValid() {
		return "—"
	}
	return a.String()
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n <= 1 {
		return s[:n]
	}
	return s[:n-1] + "…"
}

// mqttTLSConfig builds the broker connection's TLS settings, or nil
// when MQTT_TLS is off.
//
// The server name is MQTT_SERVER, which validation has already held to
// a bare host name or IP address — the name the broker's certificate
// has to carry, not a URL.
func mqttTLSConfig(cfg *config.Config) (*tls.Config, error) {
	if !cfg.MQTTTLS {
		return nil, nil
	}
	tc, err := mqtt.NewClientTLSConfigWithCA(cfg.MQTTServer, cfg.MQTTTLSCA, cfg.MQTTTLSInsecure)
	if err != nil {
		return nil, fmt.Errorf("unifi2mqtt: MQTT_TLS_CA: %w", err)
	}
	return tc, nil
}

// bridgeWill copies publisher.Will onto the client's own will type,
// field for field and with no literal of its own.
//
// A function rather than an inline literal specifically so it can be
// asserted: bridge() dials a broker and blocks, so a policy spelled
// inline there is a policy nothing checks.
func bridgeWill(w hapub.Will) *mqtt.Will {
	return &mqtt.Will{
		Topic:   w.Topic,
		Payload: w.Payload,
		QoS:     mqtt.QoS(w.QoS),
		Retain:  w.Retain,
	}
}

// newMQTTLifecycle builds the client's reconnect lifecycle with the
// breaker's Reset as its first OnConnect callback, ahead of every
// announcement registered after it. A connection drop fails each QoS 1
// publish in flight with ErrConnectionLost, and each counts, so one drop
// can leave the circuit open although the link is back; go-mqtt
// recommends Breaker.Reset from Lifecycle.OnConnect for exactly this.
func newMQTTLifecycle(client mqtt.Connector, breaker *mqtt.Breaker) *mqtt.Lifecycle {
	lc := mqtt.NewLifecycle(mqtt.DefaultLifecycle(), client)
	lc.OnConnect(func(context.Context) { breaker.Reset() })
	return lc
}

// openReports opens the diagnostic report store in diag.Dir; a directory
// that cannot be created is no reason not to run: the reports then stay in
// memory.
func openReports(logger *slog.Logger, capture *diagreport.Capture, cfg *atomic.Pointer[config.Config], consoleVersion func() string, onReport func(diagreport.Summary)) *diagreport.Store {
	opts := diagreport.Options{
		Dir:         diag.Dir(os.Getenv),
		Bridge:      diag.Bridge(),
		Capture:     capture,
		Catalog:     diag.Catalog(),
		Classifiers: []diagreport.Classifier{diag.Classify},
		Describe:    diag.Describe,
		Environment: diag.Environment(cfg.Load, consoleVersion),
		OnReport:    onReport,
		Logger:      logger,
	}
	reports, err := diagreport.Open(opts)
	if err == nil {
		return reports
	}
	logger.Warn("diagreport.open", slog.String("err", err.Error()),
		slog.String("note", "diagnostic reports are kept in memory only"))
	opts.Dir = ""
	reports, err = diagreport.Open(opts)
	if err != nil {
		// Open fails only on its directory; without one it cannot.
		panic("diagreport: " + err.Error())
	}
	return reports
}

// redactAttr masks a log attribute keyed like a secret and every known
// secret value in a string attribute, for the console.
func redactAttr(r *diagreport.Redactor) func([]string, slog.Attr) slog.Attr {
	return func(_ []string, a slog.Attr) slog.Attr {
		if r.SecretKey(a.Key) {
			return slog.String(a.Key, diagreport.Redacted)
		}
		if a.Value.Kind() == slog.KindString {
			if s := a.Value.String(); s != "" {
				if red := r.Text(s); red != s {
					return slog.String(a.Key, red)
				}
			}
		}
		return a
	}
}
