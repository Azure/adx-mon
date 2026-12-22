package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/urfave/cli/v2" // imports as package "cli"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Azure/adx-mon/alerter"
	"github.com/Azure/adx-mon/alerter/alert"
	alertrulev1 "github.com/Azure/adx-mon/api/v1"
	"github.com/Azure/adx-mon/pkg/k8s"
	"github.com/Azure/adx-mon/pkg/kustoutil"
	"github.com/Azure/adx-mon/pkg/logger"
	"github.com/Azure/adx-mon/pkg/service"
	"github.com/Azure/adx-mon/pkg/version"
)

type repeatedStringFlag struct {
	values []string
}

func (f *repeatedStringFlag) Set(value string) error {
	f.values = append(f.values, value)
	return nil
}

func validateAlertAddrs(addrs []string) error {
	for _, raw := range addrs {
		if strings.TrimSpace(raw) == "" {
			return fmt.Errorf("--alerter-address must not be empty")
		}
		if _, err := alert.ParseBaseEndpoint(raw); err != nil {
			return fmt.Errorf("invalid --alerter-address: %w", err)
		}
	}
	return nil
}

func validateDrainTimeout(d time.Duration) error {
	if d <= alert.DefaultRequestTimeout {
		return fmt.Errorf("--drain-timeout must be greater than %s", alert.DefaultRequestTimeout)
	}
	return nil
}

func (f *repeatedStringFlag) String() string {
	if f == nil || len(f.values) == 0 {
		return ""
	}
	return "[redacted]"
}

func (f *repeatedStringFlag) Values() []string {
	if f == nil || len(f.values) == 0 {
		return nil
	}
	return slices.Clone(f.values)
}

func newApp(action cli.ActionFunc) *cli.App {
	return &cli.App{
		Name:  "alerter",
		Usage: "adx-mon alerting engine for ADX",
		Flags: []cli.Flag{
			&cli.StringSliceFlag{Name: "kusto-endpoint", Usage: "Kusto endpoint in the format of <name>=<endpoint>"},
			&cli.StringSliceFlag{Name: "kusto-trusted-hosts", Usage: "Additional exact Kusto hostnames or IPs to trust (repeatable; no scheme or port)"},
			&cli.StringFlag{Name: "kubeconfig", Usage: "/etc/kubernetes/admin.conf"},
			&cli.IntFlag{Name: "port", Value: 4023, Usage: "Metrics port number"},
			&cli.StringFlag{Name: "auth-msi-id", Usage: "MSI client ID for authentication to Kusto"},
			&cli.StringFlag{Name: "auth-token", Usage: "Application token for authentication to Kusto"},
			&cli.StringFlag{Name: "cloud", Usage: "Azure cloud"},
			&cli.StringFlag{Name: "region", Usage: "Current region"},
			&cli.GenericFlag{
				Name:  "alerter-address",
				Value: &repeatedStringFlag{},
				Usage: "Address of the alert notification service (may be specified multiple times)",
			},
			&cli.IntFlag{Name: "concurrency", Value: 10, Usage: "Number of concurrent queries to run"},
			&cli.IntFlag{Name: "max-notifications", Value: 25, Usage: "Maximum number of notifications to send per rule"},
			&cli.DurationFlag{Name: "drain-timeout", Value: alert.DefaultDrainTimeout, Usage: "Maximum time to drain queued and in-flight alert notifications on shutdown"},
			&cli.StringSliceFlag{Name: "tag", Usage: "Tag in the format of <key>=<value> that applies to execution context"},
			&cli.BoolFlag{Name: "enable-pprof", Usage: "Enable pprof endpoints."},
		},
		Action: action,
		Commands: []*cli.Command{
			NewLintCommand(),
		},
		Version: version.String(),
	}
}

func alertAddrsFromContext(ctx *cli.Context) []string {
	if g, ok := ctx.Generic("alerter-address").(*repeatedStringFlag); ok {
		return g.Values()
	}
	return nil
}

func main() {
	app := newApp(realMain)

	if err := app.Run(os.Args); err != nil {
		logger.Fatal(err.Error())
	}
}

func realMain(ctx *cli.Context) error {
	logger.Infof("%s version:%s", os.Args[0], version.String())
	if err := kustoutil.AddTrustedHosts(ctx.StringSlice("kusto-trusted-hosts")); err != nil {
		return err
	}

	alertAddrs := alertAddrsFromContext(ctx)
	if err := validateAlertAddrs(alertAddrs); err != nil {
		return err
	}
	drainTimeout := ctx.Duration("drain-timeout")
	if err := validateDrainTimeout(drainTimeout); err != nil {
		return err
	}

	endpoints := make(map[string]string)
	endpointsArg := ctx.StringSlice("kusto-endpoint")
	for _, v := range endpointsArg {
		parts := strings.Split(v, "=")
		if len(parts) != 2 {
			return cli.Exit("Invalid kusto-endpoint format, expected <name>=<endpoint>", 1)
		}
		endpoints[parts[0]] = parts[1]
	}

	tags := make(map[string]string)
	tagsArg := ctx.StringSlice("tag")
	for _, v := range tagsArg {
		parts := strings.Split(v, "=")
		if len(parts) != 2 {
			return cli.Exit("Invalid tag format, expected <key>=<value>", 1)
		}
		tags[parts[0]] = parts[1]
	}

	// Always add region and cloud tags which are required params for alerter currently.
	tags["region"] = ctx.String("region")
	tags["cloud"] = ctx.String("cloud")

	for k, v := range tags {
		logger.Infof("Using tag %s=%s", k, v)
	}

	scheme := clientgoscheme.Scheme
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return err
	}
	if err := alertrulev1.AddToScheme(scheme); err != nil {
		return err
	}

	_, _, ctrlCli, err := newKubeClient(ctx)
	if err != nil {
		return err
	}

	opts := &alerter.AlerterOpts{
		Port:             ctx.Int("port"),
		KustoEndpoints:   endpoints,
		Region:           ctx.String("region"),
		Cloud:            ctx.String("cloud"),
		AlertAddrs:       alertAddrs,
		Concurrency:      ctx.Int("concurrency"),
		MaxNotifications: ctx.Int("max-notifications"),
		DrainTimeout:     drainTimeout,
		MSIID:            ctx.String("auth-msi-id"),
		KustoToken:       ctx.String("auth-token"),
		Tags:             tags,
		CtrlCli:          ctrlCli,
		EnablePprof:      ctx.Bool("enable-pprof"),
	}

	svcCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if ctx.String("lint-dir") != "" {
		return alerter.Lint(svcCtx, opts, ctx.String("lint-dir"))
	}

	svc, err := alerter.NewService(opts)
	if err != nil {
		return err
	}

	if err := svc.Open(svcCtx); err != nil {
		return err
	}

	sc := make(chan os.Signal, 1)
	signal.Notify(sc, os.Interrupt, syscall.SIGTERM)
	// Block until svc.Close() has drained, so the process does not exit mid-flush.
	service.WaitForShutdown(sc, func(sig os.Signal) {
		cancel()

		logger.Infof("Received signal %s, exiting...", sig.String())
		// Shutdown the server and cancel context
		err := svc.Close()
		if err != nil {
			logger.Error(err.Error())
		}
	})
	return nil
}

func newKubeClient(cCtx *cli.Context) (dynamic.Interface, *kubernetes.Clientset, ctrlclient.Client, error) {
	config, err := k8s.BuildConfigFromFlags("", cCtx.String("kubeconfig"))
	if err != nil {
		logger.Warnf("No kube config provided, using fake kube client")
		return nil, nil, nil, fmt.Errorf("unable to find kube config [%s]: %v", cCtx.String("kubeconfig"), err)
	}

	if config.UserAgent == "" {
		config.UserAgent = fmt.Sprintf("adx-mon-alerter/%s", version.String())
	}

	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("unable to build kube config: %v", err)
	}

	dyCli, err := dynamic.NewForConfig(config)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("unable to build dynamic client: %v", err)
	}

	ctrlCli, err := ctrlclient.New(config, ctrlclient.Options{})
	if err != nil {
		return nil, nil, nil, err
	}

	return dyCli, client, ctrlCli, nil
}
