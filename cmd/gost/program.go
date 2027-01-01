package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-gost/core/auth"
	"github.com/go-gost/core/logger"
	"github.com/go-gost/core/service"
	api_service "github.com/go-gost/x/api/service"
	xauth "github.com/go-gost/x/auth"
	"github.com/go-gost/x/config"
	"github.com/go-gost/x/config/loader"
	"github.com/go-gost/x/config/parsing"
	auth_parser "github.com/go-gost/x/config/parsing/auth"
	"github.com/go-gost/x/config/parsing/parser"
	xmetrics "github.com/go-gost/x/metrics"
	metrics "github.com/go-gost/x/metrics/service"
	xplugin "github.com/go-gost/x/plugin"
	"github.com/go-gost/x/registry"
	"github.com/judwhite/go-svc"
)

type program struct {
	mu           sync.Mutex
	stopped      bool
	srvApi       service.Service
	srvMetrics   service.Service
	srvProfiling *http.Server

	cancel context.CancelFunc
}

func (p *program) Init(env svc.Environment) error {
	if err := registerAdmissionChecks(admissionChecksFile); err != nil {
		return err
	}

	parser.Init(parser.Args{
		CfgFiles:    cfgFiles,
		Services:    services,
		Nodes:       nodes,
		Debug:       debug,
		Trace:       trace,
		ApiAddr:     apiAddr,
		MetricsAddr: metricsAddr,
	})

	return nil
}

func (p *program) Start() error {
	cfg, err := parser.Parse()
	if err != nil {
		return err
	}

	if outputFormat != "" {
		if err := cfg.Write(os.Stdout, outputFormat); err != nil {
			return err
		}
		os.Exit(0)
	}

	config.Set(cfg)

	// Enable metrics before loading services so that listener wrappers
	// can observe the enabled state at Init time.
	if cfg.Metrics != nil && cfg.Metrics.Addr != "" {
		xmetrics.Enable(true)
	}

	if err := loader.Load(cfg); err != nil {
		return err
	}

	p.mu.Lock()
	err = p.run(cfg)
	p.mu.Unlock()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGHUP)
	go p.reload(ctx, sigCh)

	return nil
}

func (p *program) run(cfg *config.Config) error {
	var (
		newApi     service.Service
		newMetrics service.Service
		err        error
	)

	if p.srvApi != nil {
		p.srvApi.Close()
		p.srvApi = nil
	}
	if cfg.API != nil {
		newApi, err = buildApiService(cfg.API)
		if err != nil {
			return err
		}
	}

	if p.srvMetrics != nil {
		p.srvMetrics.Close()
		p.srvMetrics = nil
	}
	if cfg.Metrics != nil && cfg.Metrics.Addr != "" {
		newMetrics, err = buildMetricsService(cfg.Metrics)
		if err != nil {
			if newApi != nil {
				newApi.Close()
				_ = newApi.Serve()
			}
			return err
		}
	}

	if p.srvProfiling != nil {
		p.srvProfiling.Close()
		p.srvProfiling = nil
	}
	if cfg.Profiling != nil {
		addr := cfg.Profiling.Addr
		if addr == "" {
			addr = ":6060"
		}
		s := &http.Server{
			Addr: addr,
		}
		p.srvProfiling = s

		go func() {
			defer s.Close()

			log := logger.Default().WithFields(map[string]any{"kind": "service", "service": "@profiling"})

			log.Info("listening on ", addr)
			if err := s.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				log.Error(err)
			}
		}()
	}

	if newApi != nil {
		p.srvApi = newApi
		go func(s service.Service) {
			defer s.Close()

			log := logger.Default().WithFields(map[string]any{"kind": "service", "service": "@api"})

			log.Info("listening on ", s.Addr())
			if err := s.Serve(); !errors.Is(err, http.ErrServerClosed) {
				log.Error(err)
			}
		}(newApi)
	}

	if newMetrics != nil {
		p.srvMetrics = newMetrics
		go func(s service.Service) {
			defer s.Close()

			log := logger.Default().WithFields(map[string]any{"kind": "service", "service": "@metrics"})

			log.Info("listening on ", s.Addr())
			if err := s.Serve(); !errors.Is(err, http.ErrServerClosed) {
				log.Error(err)
			}
		}(newMetrics)
	}

	startServices()

	return nil
}

func (p *program) Stop() error {
	if p.cancel != nil {
		p.cancel()
	}

	p.mu.Lock()
	p.stopped = true

	for name := range registry.ServiceRegistry().GetAll() {
		registry.ServiceRegistry().Unregister(name)
		logger.Default().Debugf("service %s shutdown", name)
	}

	if p.srvApi != nil {
		p.srvApi.Close()
		p.srvApi = nil
		logger.Default().Debug("service @api shutdown")
	}
	if p.srvMetrics != nil {
		p.srvMetrics.Close()
		p.srvMetrics = nil
		logger.Default().Debug("service @metrics shutdown")
	}
	if p.srvProfiling != nil {
		p.srvProfiling.Close()
		p.srvProfiling = nil
		logger.Default().Debug("service @profiling shutdown")
	}
	// Stop admission polling and any running local check before process exit.
	for name := range registry.AdmissionRegistry().GetAll() {
		registry.AdmissionRegistry().Unregister(name)
	}
	p.mu.Unlock()

	xplugin.Shutdown()

	return nil
}

func (p *program) reload(ctx context.Context, c chan os.Signal) {
	defer signal.Stop(c)

	var ticker <-chan time.Time
	if reload > 0 {
		t := time.NewTicker(reload)
		defer t.Stop()
		ticker = t.C
	}

	for {
		select {
		case <-c:
			if err := p.reloadConfig(); err != nil {
				logger.Default().Error(err)
			} else {
				logger.Default().Info("config reloaded")
			}

		case <-ticker:
			if err := p.reloadConfig(); err != nil {
				logger.Default().Errorf("auto reload: %v", err)
			} else {
				logger.Default().Debug("config auto reloaded")
			}

		case <-ctx.Done():
			return
		}
	}
}

func (p *program) reloadConfig() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.stopped {
		return nil
	}

	cfg, err := parser.Parse()
	if err != nil {
		return err
	}

	prevCfg := config.Global()
	prevTLS := parsing.DefaultTLSConfig()
	prevLogger := logger.Default()
	prevMetricsEnabled := xmetrics.IsEnabled()

	xmetrics.Enable(cfg.Metrics != nil && cfg.Metrics.Addr != "")

	started, err := loader.LoadWithStatus(cfg)
	if err != nil {
		if !started {
			if prevLogger != nil {
				logger.SetDefault(prevLogger)
			}
			xmetrics.Enable(prevMetricsEnabled)
			return err
		}
		if rollbackErr := p.rollback(prevCfg, prevTLS, prevLogger, prevMetricsEnabled, false); rollbackErr != nil {
			return errors.Join(err, rollbackErr)
		}
		return err
	}

	if err := p.run(cfg); err != nil {
		if rollbackErr := p.rollback(prevCfg, prevTLS, prevLogger, prevMetricsEnabled, true); rollbackErr != nil {
			return errors.Join(err, rollbackErr)
		}
		return err
	}

	config.Set(cfg)

	return nil
}

func (p *program) rollback(prevCfg *config.Config, prevTLS *tls.Config, prevLogger logger.Logger, prevMetricsEnabled bool, restartAux bool) error {
	unregisterServices()
	if prevLogger != nil {
		logger.SetDefault(prevLogger)
	}
	if prevTLS != nil {
		parsing.SetDefaultTLSConfig(prevTLS)
	}
	xmetrics.Enable(prevMetricsEnabled)
	config.Set(prevCfg)

	if prevCfg == nil {
		return nil
	}

	if err := loader.Load(prevCfg); err != nil {
		unregisterServices()
		if prevLogger != nil {
			logger.SetDefault(prevLogger)
		}
		if prevTLS != nil {
			parsing.SetDefaultTLSConfig(prevTLS)
		}
		return fmt.Errorf("rollback config: %w", err)
	}

	if restartAux {
		if err := p.run(prevCfg); err != nil {
			startServices()
			return fmt.Errorf("rollback services: %w", err)
		}
		return nil
	}

	startServices()
	return nil
}

func startServices() {
	for _, svc := range registry.ServiceRegistry().GetAll() {
		svc := svc
		go func() {
			svc.Serve()
		}()
	}
}

func unregisterServices() {
	for name := range registry.ServiceRegistry().GetAll() {
		registry.ServiceRegistry().Unregister(name)
	}
}

func buildApiService(cfg *config.APIConfig) (service.Service, error) {
	var authers []auth.Authenticator
	if auther := auth_parser.ParseAutherFromAuth(cfg.Auth); auther != nil {
		authers = append(authers, auther)
	}
	if cfg.Auther != "" {
		authers = append(authers, registry.AutherRegistry().Get(cfg.Auther))
	}

	var auther auth.Authenticator
	if len(authers) > 0 {
		auther = xauth.AuthenticatorGroup(authers...)
	}

	network := "tcp"
	addr := cfg.Addr
	if strings.HasPrefix(addr, "unix://") {
		network = "unix"
		addr = strings.TrimPrefix(addr, "unix://")
	}
	return api_service.NewService(
		network, addr,
		api_service.PathPrefixOption(cfg.PathPrefix),
		api_service.AccessLogOption(cfg.AccessLog),
		api_service.AutherOption(auther),
	)
}

func buildMetricsService(cfg *config.MetricsConfig) (service.Service, error) {
	auther := auth_parser.ParseAutherFromAuth(cfg.Auth)
	if cfg.Auther != "" {
		auther = registry.AutherRegistry().Get(cfg.Auther)
	}

	network := "tcp"
	addr := cfg.Addr
	if strings.HasPrefix(addr, "unix://") {
		network = "unix"
		addr = strings.TrimPrefix(addr, "unix://")
	}
	return metrics.NewService(
		network, addr,
		metrics.PathOption(cfg.Path),
		metrics.AutherOption(auther),
	)
}
