package main

import (
	"context"

	"github.com/theia-vision-inc/sbx/provider"
	"github.com/theia-vision-inc/sbx/provider/lambdamicrovm"
)

// providers is the one place the CLI names providers; adding one is one line here.
var providers = map[string]factory{
	"lambda-microvm": entry(lambdamicrovm.New),
}

type factory func(ctx context.Context, c *config, name string) (provider.Provider, error)

// entry builds a provider from its [providers.<name>] table decoded into its own Config type.
func entry[C any, P provider.Provider](newProvider func(context.Context, C) (P, error)) factory {
	return func(ctx context.Context, c *config, name string) (provider.Provider, error) {
		var settings C
		if err := c.decodeProvider(name, &settings); err != nil {
			return nil, err
		}
		p, err := newProvider(ctx, settings)
		if err != nil {
			return nil, err
		}
		return p, nil
	}
}
