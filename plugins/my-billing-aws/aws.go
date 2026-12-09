package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"cloud.google.com/go/compute/metadata"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/costexplorer"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

// Region is the region of the Cost Explorer endpoint, ce.us-east-1.amazonaws.com.
const Region = "us-east-1"

// RoleSessionName names the sessions of -role-arn in the role's CloudTrail events.
const RoleSessionName = "my-billing-aws"

// The values of -web-identity.
const (
	WebIdentityNone   = ""
	WebIdentityGoogle = "google"
)

var roleARNRe = regexp.MustCompile(`^arn:aws[a-z-]*:iam::[0-9]{12}:role/[\w+=,.@/-]+$`)

// CheckRoleARN accepts the ARN of an IAM role, arn:aws:iam::123456789012:role/name.
func CheckRoleARN(v string) error {
	if !roleARNRe.MatchString(v) {
		return fmt.Errorf("%q is not the ARN of an IAM role, such as arn:aws:iam::123456789012:role/my-billing", v)
	}
	return nil
}

// AWSOptions choose the credentials of the client.
type AWSOptions struct {
	RoleARN        string
	RoleExternalID string
	WebIdentity    string
}

// NewCostExplorer returns the client of Cost Explorer in Region, with the credentials of o, and those credentials.
// The default chain is read here but its credentials are retrieved only by a fetch, so the plugin starts without
// them. The SDK does not retry: each attempt is a billed request, which the caps must count.
func NewCostExplorer(ctx context.Context, o AWSOptions) (*costexplorer.Client, aws.CredentialsProvider, error) {
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRetryer(func() aws.Retryer { return aws.NopRetryer{} }))
	if err != nil {
		return nil, nil, err
	}
	switch {
	case o.WebIdentity == WebIdentityGoogle:
		if o.RoleARN == "" {
			return nil, nil, errors.New("-web-identity google needs -role-arn")
		}
		cfg.Credentials = webIdentityCredentials(cfg, o.RoleARN, metadata.NewClient(nil))
	case o.WebIdentity != WebIdentityNone:
		return nil, nil, fmt.Errorf("-web-identity: unknown %q; want google", o.WebIdentity)
	case o.RoleARN != "":
		cfg.Credentials = assumeRoleCredentials(cfg, o.RoleARN, o.RoleExternalID)
	}
	client := costexplorer.NewFromConfig(cfg, func(co *costexplorer.Options) {
		co.Region = Region
	})
	return client, cfg.Credentials, nil
}

func stsClient(cfg aws.Config) *sts.Client {
	return sts.NewFromConfig(cfg, func(so *sts.Options) {
		if so.Region == "" {
			so.Region = Region
		}
	})
}

// assumeRoleCredentials are those of AssumeRole of roleARN, with the credentials of the default chain, refreshed
// before they expire.
func assumeRoleCredentials(cfg aws.Config, roleARN, externalID string) aws.CredentialsProvider {
	p := stscreds.NewAssumeRoleProvider(stsClient(cfg), roleARN, func(ro *stscreds.AssumeRoleOptions) {
		ro.RoleSessionName = RoleSessionName
		if externalID != "" {
			ro.ExternalID = aws.String(externalID)
		}
	})
	return aws.NewCredentialsCache(p)
}

// webIdentityCredentials are those of AssumeRoleWithWebIdentity of roleARN with the Google ID token of the instance
// (audience: roleARN), refreshed before they expire. The SDK sends that call unsigned: it needs no other credentials.
func webIdentityCredentials(cfg aws.Config, roleARN string, md MetadataClient) aws.CredentialsProvider {
	p := stscreds.NewWebIdentityRoleProvider(stsClient(cfg), roleARN, GoogleIDToken{Client: md, Audience: roleARN},
		func(wo *stscreds.WebIdentityRoleOptions) { wo.RoleSessionName = RoleSessionName })
	return aws.NewCredentialsCache(p)
}

// identityTimeout bounds a read of the ID token from the metadata server.
const identityTimeout = 10 * time.Second

// MetadataClient is the call of *metadata.Client that GoogleIDToken makes.
type MetadataClient interface {
	GetWithContext(ctx context.Context, suffix string) (string, error)
}

// GoogleIDToken is the stscreds.IdentityTokenRetriever of a process on Google Cloud (Cloud Run): the ID token of the
// instance's service account, from the metadata server, for Audience. AWS trusts it through the identity provider
// accounts.google.com.
type GoogleIDToken struct {
	Client   MetadataClient
	Audience string
}

// GetIdentityToken implements stscreds.IdentityTokenRetriever.
func (g GoogleIDToken) GetIdentityToken() ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), identityTimeout)
	defer cancel()
	token, err := g.Client.GetWithContext(ctx, "instance/service-accounts/default/identity?audience="+url.QueryEscape(g.Audience)+"&format=full")
	if err != nil {
		return nil, fmt.Errorf("google ID token: %w", err)
	}
	if token = strings.TrimSpace(token); token == "" {
		return nil, errors.New("google ID token: the metadata server returned none")
	}
	return []byte(token), nil
}
