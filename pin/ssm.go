package pin

import (
	"context"
	"errors"
	"regexp"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
)

var prefixRule = regexp.MustCompile(`^(/[A-Za-z0-9_.-]+)+$`)

type ssmAPI interface {
	PutParameter(ctx context.Context, in *ssm.PutParameterInput, opts ...func(*ssm.Options)) (*ssm.PutParameterOutput, error)
	GetParameter(ctx context.Context, in *ssm.GetParameterInput, opts ...func(*ssm.Options)) (*ssm.GetParameterOutput, error)
}

type ssmBackend struct {
	client ssmAPI
	prefix string
}

func openSSM(ctx context.Context, prefix string) (*ssmBackend, error) {
	if !prefixRule.MatchString(prefix) {
		return nil, errors.New("an ssm: location names a parameter path such as /sbx/pins")
	}
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, err
	}
	return &ssmBackend{client: ssm.NewFromConfig(cfg), prefix: prefix}, nil
}

func (s *ssmBackend) put(ctx context.Context, name, value string) error {
	_, err := s.client.PutParameter(ctx, &ssm.PutParameterInput{
		Name:      aws.String(s.prefix + "/" + name),
		Value:     aws.String(value),
		Type:      types.ParameterTypeString,
		Overwrite: aws.Bool(true),
	})
	return err
}

func (s *ssmBackend) get(ctx context.Context, name string) (string, error) {
	out, err := s.client.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(s.prefix + "/" + name)})
	var missing *types.ParameterNotFound
	if errors.As(err, &missing) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	return aws.ToString(out.Parameter.Value), nil
}
