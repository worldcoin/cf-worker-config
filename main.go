// cf-worker-config is an idempotent reconciler for Cloudflare Worker
// Git integration. It manages the gap between Terraform (infra) and wrangler.jsonc
// (runtime) — specifically the Workers Builds configuration that has no Terraform
// provider support and no wrangler CLI coverage.
//
// Usage:
//
//	cf-worker-config plan   --config cf-worker-config.json --worker tfh-website-dev
//	cf-worker-config apply  --config cf-worker-config.json --worker tfh-website-dev
//	cf-worker-config status --config cf-worker-config.json --worker tfh-website-dev
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
)

const (
	exitInterrupt  = 130
	exitTerminated = 143
)

func main() {
	if err := Run(os.Args[1:]); err != nil {
		switch {
		case errors.Is(err, errTerminated):
			os.Exit(exitTerminated)
		case errors.Is(err, context.Canceled):
			os.Exit(exitInterrupt)
		}
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}
