package main

import (
	"context"

	"github.com/theia-vision-inc/sbx/provider"
	"github.com/theia-vision-inc/sbx/provider/lambdamicrovm"
	"github.com/theia-vision-inc/sbx/provider/local"
	"github.com/theia-vision-inc/sbx/provider/modal"
	"github.com/theia-vision-inc/sbx/provider/vercel"
)

// providers is the one place the CLI names providers; adding one is one line here.
var providers = map[string]factory{
	"lambda-microvm": entry(lambdamicrovm.New),
	"vercel":         entry(noContext(vercel.New)),
	"modal":          entry(noContext(modal.New)),
	"local":          entry(noContext(local.New)),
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

// noContext adapts a constructor that takes no context to entry.
func noContext[C, P any](newProvider func(C) (P, error)) func(context.Context, C) (P, error) {
	return func(_ context.Context, settings C) (P, error) { return newProvider(settings) }
}
