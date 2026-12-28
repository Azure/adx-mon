package main

import (
	"testing"
	"time"

	"github.com/Azure/adx-mon/alerter/alert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"
)

func TestAlerterAddressFlag_OmittedRepeatAndCommas(t *testing.T) {
	t.Run("omitted flag leaves AlertAddrs empty", func(t *testing.T) {
		var got []string
		app := newApp(func(ctx *cli.Context) error {
			got = alertAddrsFromContext(ctx)
			require.NoError(t, validateAlertAddrs(got))
			return nil
		})

		err := app.Run([]string{"alerter"})
		require.NoError(t, err)
		require.Empty(t, got)
	})

	t.Run("repeated flags preserve literal commas and query strings without splitting", func(t *testing.T) {
		var got []string
		app := newApp(func(ctx *cli.Context) error {
			got = alertAddrsFromContext(ctx)
			require.NoError(t, validateAlertAddrs(got))
			return nil
		})

		err := app.Run([]string{
			"alerter",
			"--alerter-address=https://receiver-a.example/team,prod?env=a,b&sig=1",
			"--alerter-address=http://receiver-b.example:8080/v1/alerts",
		})
		require.NoError(t, err)
		require.Equal(t, []string{
			"https://receiver-a.example/team,prod?env=a,b&sig=1",
			"http://receiver-b.example:8080/v1/alerts",
		}, got)
	})

	t.Run("explicitly empty flag fails startup", func(t *testing.T) {
		for _, emptyVal := range []string{"", "   "} {
			app := newApp(func(ctx *cli.Context) error {
				return validateAlertAddrs(alertAddrsFromContext(ctx))
			})
			err := app.Run([]string{"alerter", "--alerter-address=" + emptyVal})
			require.Error(t, err)
			require.Contains(t, err.Error(), "--alerter-address must not be empty")
		}
	})

	t.Run("invalid URL fails startup", func(t *testing.T) {
		app := newApp(func(ctx *cli.Context) error {
			return validateAlertAddrs(alertAddrsFromContext(ctx))
		})

		err := app.Run([]string{"alerter", "--alerter-address=https://user:secret@hooks.example.com:SECRET_PORT/path?sig=SECRET"})
		require.EqualError(t, err, "invalid --alerter-address: invalid notification endpoint URL")
	})
}

func TestDrainTimeoutFlag(t *testing.T) {
	t.Run("defaults to alert.DefaultDrainTimeout", func(t *testing.T) {
		var got time.Duration
		app := newApp(func(ctx *cli.Context) error {
			got = ctx.Duration("drain-timeout")
			return validateDrainTimeout(got)
		})
		require.NoError(t, app.Run([]string{"alerter"}))
		require.Equal(t, alert.DefaultDrainTimeout, got)
	})

	t.Run("accepts custom positive duration", func(t *testing.T) {
		var got time.Duration
		app := newApp(func(ctx *cli.Context) error {
			got = ctx.Duration("drain-timeout")
			return validateDrainTimeout(got)
		})
		require.NoError(t, app.Run([]string{"alerter", "--drain-timeout=90s"}))
		require.Equal(t, 90*time.Second, got)
	})

	t.Run("rejects durations at or below the per-request timeout", func(t *testing.T) {
		for _, raw := range []string{"0s", "-5s", "15s", alert.DefaultRequestTimeout.String()} {
			app := newApp(func(ctx *cli.Context) error {
				return validateDrainTimeout(ctx.Duration("drain-timeout"))
			})
			err := app.Run([]string{"alerter", "--drain-timeout=" + raw})
			require.EqualError(t, err, "--drain-timeout must be greater than "+alert.DefaultRequestTimeout.String())
		}
	})
}
