package modal

import (
	"context"
	"errors"
	"sync"
	"time"

	sdk "github.com/modal-labs/modal-client/go"
	pb "github.com/modal-labs/modal-client/go/proto/modal_proto"
	"google.golang.org/grpc"
)

// modalSDK is modalAPI over Modal's Go SDK, under one App it creates on first use.
type modalSDK struct {
	client *sdk.Client
	name   string
	mu     sync.Mutex
	app    *sdk.App
}

func (m *modalSDK) application(ctx context.Context) (*sdk.App, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.app != nil {
		return m.app, nil
	}
	app, err := m.client.Apps.FromName(ctx, m.name, &sdk.AppFromNameParams{CreateIfMissing: true})
	if err != nil {
		return nil, err
	}
	m.app = app
	return app, nil
}

func (m *modalSDK) published(ctx context.Context, image string) (bool, error) {
	_, err := m.client.Images.FromName(ctx, image, nil)
	var missing sdk.NotFoundError
	if errors.As(err, &missing) {
		return false, nil
	}
	return err == nil, err
}

func (m *modalSDK) publish(ctx context.Context, ref, secret string, ecr bool, image string) error {
	app, err := m.application(ctx)
	if err != nil {
		return err
	}
	var credentials *sdk.Secret
	if secret != "" {
		if credentials, err = m.client.Secrets.FromName(ctx, secret, nil); err != nil {
			return err
		}
	}
	source := m.client.Images.FromRegistry(ref, &sdk.ImageFromRegistryParams{Secret: credentials})
	if ecr {
		source = m.client.Images.FromAwsEcr(ref, credentials, nil)
	}
	built, err := source.Build(ctx, app, nil)
	if err != nil {
		return err
	}
	return built.Publish(ctx, image, nil)
}

func (m *modalSDK) create(ctx context.Context, image string, params *sdk.SandboxCreateParams) (string, error) {
	app, err := m.application(ctx)
	if err != nil {
		return "", err
	}
	named, err := m.client.Images.FromName(ctx, image, nil)
	if err != nil {
		return "", err
	}
	sandbox, err := m.client.Sandboxes.Create(ctx, app, named, params)
	if err != nil {
		return "", err
	}
	return sandbox.SandboxID, nil
}

func (m *modalSDK) sandbox(ctx context.Context, id string) (*sdk.Sandbox, error) {
	return m.client.Sandboxes.FromID(ctx, id, nil)
}

func (m *modalSDK) stdin(ctx context.Context, id string, data []byte) error {
	sandbox, err := m.sandbox(ctx, id)
	if err != nil {
		return err
	}
	if _, err := sandbox.Stdin.Write(data); err != nil {
		return err
	}
	return sandbox.Stdin.Close()
}

func (m *modalSDK) tags(ctx context.Context, id string) (map[string]string, error) {
	sandbox, err := m.sandbox(ctx, id)
	if err != nil {
		return nil, err
	}
	return sandbox.GetTags(ctx, nil)
}

func (m *modalSDK) poll(ctx context.Context, id string) (*int, error) {
	sandbox, err := m.sandbox(ctx, id)
	if err != nil {
		return nil, err
	}
	return sandbox.Poll(ctx, nil)
}

func (m *modalSDK) list(ctx context.Context, tags map[string]string) ([]string, error) {
	app, err := m.application(ctx)
	if err != nil {
		return nil, err
	}
	sandboxes, err := m.client.Sandboxes.List(ctx, &sdk.SandboxListParams{AppID: app.AppID, Tags: tags})
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for sandbox, err := range sandboxes {
		if err != nil {
			return nil, err
		}
		ids = append(ids, sandbox.SandboxID)
	}
	return ids, nil
}

func (m *modalSDK) tunnels(ctx context.Context, id string, timeout time.Duration) (map[int]*sdk.Tunnel, error) {
	sandbox, err := m.sandbox(ctx, id)
	if err != nil {
		return nil, err
	}
	return sandbox.Tunnels(ctx, timeout, nil)
}

func (m *modalSDK) terminate(ctx context.Context, id string) error {
	sandbox, err := m.sandbox(ctx, id)
	if err != nil {
		return err
	}
	_, err = sandbox.Terminate(ctx, nil)
	return err
}

// vmRuntime asks Modal for the VM runtime on every sandbox create, which this SDK release has no parameter for.
func vmRuntime(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	if create, ok := req.(*pb.SandboxCreateRequest); ok {
		create.GetDefinition().SetRuntime("vm")
	}
	return invoker(ctx, method, req, reply, cc, opts...)
}
