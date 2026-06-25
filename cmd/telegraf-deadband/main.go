package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	// Register the deadband processor with telegraf's plugin registry.
	_ "github.com/GardSvard/telegraf-deadband/plugins/processors/deadband"

	"github.com/influxdata/telegraf/plugins/common/shim"
)

var (
	pollInterval         = flag.Duration("poll_interval", 1*time.Second, "how often to flush metrics")
	pollIntervalDisabled = flag.Bool("poll_interval_disabled", false, "disable polling; flush on the plugin's own schedule")
	configFile           = flag.String("config", "", "path to the config file for this plugin")
)

func main() {
	flag.Parse()
	if *pollIntervalDisabled {
		*pollInterval = shim.PollIntervalDisabled
	}

	s := shim.New()

	// If a config file is given, load it; otherwise the imported plugin runs
	// with its defaults.
	if err := s.LoadConfig(configFile); err != nil {
		fmt.Fprintf(os.Stderr, "error loading config: %s\n", err)
		os.Exit(1)
	}

	// Process metrics from stdin and write results to stdout until stdin closes
	// or we receive a termination signal.
	if err := s.Run(*pollInterval); err != nil {
		fmt.Fprintf(os.Stderr, "error running deadband processor: %s\n", err)
		os.Exit(1)
	}
}
