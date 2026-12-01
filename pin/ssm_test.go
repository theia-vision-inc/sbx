package pin

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/smithy-go"
	"github.com/theia-vision-inc/sbx/build"
)

const ssmKey build.ImageKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// fakeSSM keeps parameters in memory and fails every call with err when it is set.
type fakeSSM struct {
	params map[string]string
	puts   []*ssm.PutParameterInput
	err    error
}

func (f *fakeSSM) PutParameter(_ context.Context, in *ssm.PutParameterInput, _ ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.puts = append(f.puts, in)
	if _, ok := f.params[*in.Name]; ok && !aws.ToBool(in.Overwrite) {
		return nil, &types.ParameterAlreadyExists{Message: aws.String("exists")}
	}
	f.params[*in.Name] = *in.Value
	return &ssm.PutParameterOutput{}, nil
}

func (f *fakeSSM) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	value, ok := f.params[*in.Name]
	if !ok {
		return nil, &types.ParameterNotFound{Message: aws.String("not found")}
	}
	return &ssm.GetParameterOutput{Parameter: &types.Parameter{Name: in.Name, Value: aws.String(value)}}, nil
}

func ssmStore(fake *fakeSSM) *Store {
	return &Store{location: "ssm:/sbx/pins", backend: &ssmBackend{client: fake, prefix: "/sbx/pins"}}
}

//----//
// TESTS FOR the SSM backend (against a fake SDK client)
//----//

func TestSSMRoundTripAndOverwrite(t *testing.T) {
	fake := &fakeSSM{params: map[string]string{}}
	store := ssmStore(fake)
	ctx := context.Background()
	moved := build.ImageKey("fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210")
	for _, key := range []build.ImageKey{ssmKey, moved} {
		if err := store.Pin(ctx, "theia/main", key); err != nil {
			t.Fatalf("Pin: %v", err)
		}
		if got, err := store.Resolve(ctx, "theia/main"); err != nil || got != key {
			t.Fatalf("Resolve = %q, %v; want %q", got, err, key)
		}
	}
	put := fake.puts[0]
	if aws.ToString(put.Name) != "/sbx/pins/theia/main" || put.Type != types.ParameterTypeString || !aws.ToBool(put.Overwrite) {
		t.Errorf("PutParameter input = %+v, want an overwriting String parameter /sbx/pins/theia/main", put)
	}
}

func TestSSMMissingParameterIsNotFound(t *testing.T) {
	_, err := ssmStore(&fakeSSM{params: map[string]string{}}).Resolve(context.Background(), "theia/main")
	var got *NotFoundError
	if !errors.As(err, &got) || got.Name != "theia/main" || got.Location != "ssm:/sbx/pins" {
		t.Fatalf("Resolve error = %v, want a *NotFoundError", err)
	}
}

func TestSSMMalformedValueIsRefused(t *testing.T) {
	fake := &fakeSSM{params: map[string]string{"/sbx/pins/theia/main": "latest"}}
	_, err := ssmStore(fake).Resolve(context.Background(), "theia/main")
	var got *Error
	if !errors.As(err, &got) || got.Err == nil {
		t.Fatalf("Resolve error = %v, want a *pin.Error", err)
	}
}

func TestSSMErrorKeepsTheCauseAndAWSCode(t *testing.T) {
	denied := &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized"}
	plain := errors.New("dial tcp: no route to host")
	cases := map[string]struct {
		err  error
		code string
	}{
		"api error":   {denied, "AccessDeniedException"},
		"typed error": {&types.ParameterLimitExceeded{Message: aws.String("too many")}, "ParameterLimitExceeded"},
		"no api code": {plain, ""},
	}
	for label, c := range cases {
		t.Run(label, func(t *testing.T) {
			store := ssmStore(&fakeSSM{params: map[string]string{}, err: c.err})
			_, resolveErr := store.Resolve(context.Background(), "theia/main")
			for _, err := range []error{store.Pin(context.Background(), "theia/main", ssmKey), resolveErr} {
				var got *Error
				if !errors.As(err, &got) || got.Code != c.code || !errors.Is(err, c.err) || got.Name != "theia/main" {
					t.Errorf("error = %#v, want a *pin.Error with code %q wrapping %v", err, c.code, c.err)
				}
			}
		})
	}
}

func TestOpenSSMUsesThePrefix(t *testing.T) {
	store, err := Open(context.Background(), "ssm:/sbx/pins")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	backend, ok := store.backend.(*ssmBackend)
	if !ok || backend.prefix != "/sbx/pins" || backend.client == nil {
		t.Errorf("backend = %#v, want an SSM client under /sbx/pins", store.backend)
	}
}
