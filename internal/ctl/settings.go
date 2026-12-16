package ctl

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/meghrazchi/concord/pkg/concord"
)

// Environment variables of "concordctl settings".
const (
	EnvAPIURL = "CONCORD_API_URL"
	EnvAPIKey = "CONCORD_API_KEY" //nolint:gosec // the name of the variable, not a credential
)

const settingsUsage = `Usage: concordctl settings list [--category <name>] [--json]
       concordctl settings get [--json] <key>
       concordctl settings set [--json] <key> <value>
       concordctl settings reset [--json] <key>

The organization's settings (ADR-032): each has a default, may be set by the
plan, and may be changed by the organization within the range its plan allows.

  list    The settings with their effective value and where it comes from
          (default, plan, organization or override).
  get     One setting, with the range it may be changed within.
  set     Set the organization's value. The value is JSON (500, true) or
          plain text (1h); a value outside the range is refused with
          SETTING_OUT_OF_RANGE, and a setting that staff overrode with
          SETTING_NOT_EDITABLE. Needs the settings:write scope.
  reset   Remove the organization's value; the plan's value or the default
          applies again.

Environment:
  CONCORD_API_KEY  an API key with settings:read (and settings:write to
                   change); never printed
  CONCORD_API_URL  the API origin; default https://api.concord.email
`

func runSettings(ctx context.Context, args []string, sio IO) int {
	if len(args) == 0 {
		printText(sio.Stderr, settingsUsage)
		return ExitUsage
	}
	action, rest := args[0], args[1:]
	switch action {
	case "list", "get", "set", "reset":
		return runSettingsAction(ctx, action, rest, sio)
	case "help", "-h", "-help", "--help":
		printText(sio.Stdout, settingsUsage)
		return ExitOK
	default:
		printText(sio.Stderr, fmt.Sprintf("concordctl settings: unknown action %q\n\n%s", action, settingsUsage))
		return ExitUsage
	}
}

// settingsArgs is how many positional arguments each action takes.
var settingsArgs = map[string]int{"list": 0, "get": 1, "set": 2, "reset": 1}

func runSettingsAction(ctx context.Context, action string, args []string, sio IO) int {
	flags := flag.NewFlagSet("settings "+action, flag.ContinueOnError)
	flags.Usage = func() { printText(sio.Stderr, settingsUsage) }
	category := flags.String("category", "", "list one category only (list)")
	asJSON := flags.Bool("json", false, "print as JSON")
	timeout := flags.Duration("timeout", 30*time.Second, "timeout of the call")
	flags.SetOutput(sio.Stderr)
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if flags.NArg() != settingsArgs[action] {
		return settingsUsageError(sio, "settings "+action, fmt.Sprintf("expected %d argument(s), got %d", settingsArgs[action], flags.NArg()))
	}
	client, err := newAPIClient(sio)
	if err != nil {
		return settingsUsageError(sio, "settings "+action, err.Error())
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	var settings []concord.Setting
	switch action {
	case "list":
		for setting, listErr := range client.Settings(ctx, *category, nil) {
			if listErr != nil {
				return settingsFailure(sio, action, listErr)
			}
			settings = append(settings, setting)
		}
	case "get":
		setting, getErr := client.GetSetting(ctx, flags.Arg(0))
		if getErr != nil {
			return settingsFailure(sio, action, getErr)
		}
		settings = []concord.Setting{*setting}
	case "set":
		setting, setErr := client.UpdateSetting(ctx, flags.Arg(0), parseSettingValue(flags.Arg(1)))
		if setErr != nil {
			return settingsFailure(sio, action, setErr)
		}
		settings = []concord.Setting{*setting}
	default:
		setting, resetErr := client.ResetSetting(ctx, flags.Arg(0))
		if resetErr != nil {
			return settingsFailure(sio, action, resetErr)
		}
		settings = []concord.Setting{*setting}
	}
	return printSettings(sio, settings, *asJSON)
}

// newAPIClient builds the SDK client from CONCORD_API_KEY and CONCORD_API_URL.
// Errors never contain the key.
func newAPIClient(sio IO) (*concord.Client, error) {
	key := lookupEnv(sio, EnvAPIKey)
	if key == "" {
		return nil, fmt.Errorf("%s must be set", EnvAPIKey)
	}
	opts := []concord.Option{}
	if base := lookupEnv(sio, EnvAPIURL); base != "" {
		opts = append(opts, concord.WithBaseURL(base))
	}
	if sio.HTTPClient != nil {
		opts = append(opts, concord.WithHTTPClient(sio.HTTPClient))
	}
	client, err := concord.New(key, opts...)
	if err != nil {
		return nil, fmt.Errorf("%s or %s is not usable: %w", EnvAPIKey, EnvAPIURL, err)
	}
	return client, nil
}

// parseSettingValue reads a value as JSON and falls back to plain text, so
// 500 and true keep their type and 1h stays text.
func parseSettingValue(text string) any {
	var value any
	if err := json.Unmarshal([]byte(text), &value); err != nil || value == nil {
		return text
	}
	switch value.(type) {
	case float64, bool, string:
		return value
	default:
		return text
	}
}

func settingsUsageError(sio IO, command, msg string) int {
	printText(sio.Stderr, "concordctl "+command+": "+msg+"\n")
	return ExitUsage
}

func settingsFailure(sio IO, action string, err error) int {
	text := "the API cannot be reached"
	var apiErr *concord.Error
	if errors.As(err, &apiErr) {
		text = apiErr.Error()
	}
	printText(sio.Stderr, fmt.Sprintf("concordctl settings %s: the API refused: %s\n", action, text))
	return ExitError
}

func printSettings(sio IO, settings []concord.Setting, asJSON bool) int {
	if asJSON {
		encoded, err := json.MarshalIndent(settings, "", "  ")
		if err != nil {
			return ExitError
		}
		printText(sio.Stdout, string(encoded)+"\n")
		return ExitOK
	}
	var out strings.Builder
	for i := range settings {
		setting := &settings[i]
		editable := "locked"
		if setting.Editable {
			editable = "editable"
		}
		fmt.Fprintf(&out, "%s = %v (%s, %s)\n", setting.Key, setting.Value, setting.Source, editable)
	}
	printText(sio.Stdout, out.String())
	return ExitOK
}
