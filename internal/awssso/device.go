// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package awssso

import (
	"context"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssooidc"
)

// The registration wardynd asks for: a public client that may use the device
// code and renew with a refresh token, scoped to account access (what the AWS
// CLI's own sso-session asks for).
const (
	clientName      = "wardyn"
	clientType      = "public"
	deviceGrantType = "urn:ietf:params:oauth:grant-type:device_code"
	refreshGrant    = "refresh_token"
	accessScope     = "sso:account:access"
)

// defaultInterval is RFC 8628's polling interval when AWS names none.
const defaultInterval = 5 * time.Second

// Registration is the client registration a device code is redeemed with.
type Registration struct {
	ClientID     string
	ClientSecret string
	ExpiresAt    time.Time
}

// Device is a started device authorization.
type Device struct {
	Registration
	DeviceCode              string
	UserCode                string
	VerificationURI         string
	VerificationURIComplete string
	ExpiresIn               time.Duration
	Interval                time.Duration
}

// Tokens is a redeemed device code.
type Tokens struct {
	AccessToken  string
	RefreshToken string
	ExpiresIn    time.Duration
}

// Start registers a client and starts a device authorization for the access
// portal startURL.
func (c *Client) Start(ctx context.Context, startURL string) (Device, error) {
	reg, err := c.oidc.RegisterClient(ctx, &ssooidc.RegisterClientInput{
		ClientName: aws.String(clientName),
		ClientType: aws.String(clientType),
		GrantTypes: []string{deviceGrantType, refreshGrant},
		Scopes:     []string{accessScope},
	})
	if err != nil {
		return Device{}, classify("register-client", err)
	}
	d := Device{Registration: Registration{
		ClientID: aws.ToString(reg.ClientId), ClientSecret: aws.ToString(reg.ClientSecret),
		ExpiresAt: time.Unix(reg.ClientSecretExpiresAt, 0).UTC(),
	}}
	auth, err := c.oidc.StartDeviceAuthorization(ctx, &ssooidc.StartDeviceAuthorizationInput{
		ClientId: reg.ClientId, ClientSecret: reg.ClientSecret, StartUrl: aws.String(startURL),
	})
	if err != nil {
		return Device{}, classify("start-device-authorization", err)
	}
	d.DeviceCode, d.UserCode = aws.ToString(auth.DeviceCode), aws.ToString(auth.UserCode)
	d.VerificationURI, d.VerificationURIComplete = aws.ToString(auth.VerificationUri), aws.ToString(auth.VerificationUriComplete)
	d.ExpiresIn = time.Duration(auth.ExpiresIn) * time.Second
	d.Interval = time.Duration(auth.Interval) * time.Second
	if d.Interval <= 0 {
		d.Interval = defaultInterval
	}
	return d, nil
}

// Redeem asks once whether deviceCode has been approved. A pending,
// slowed-down, expired, declined or spent code is an *Error of that Kind.
func (c *Client) Redeem(ctx context.Context, reg Registration, deviceCode string) (Tokens, error) {
	out, err := c.oidc.CreateToken(ctx, &ssooidc.CreateTokenInput{
		ClientId: aws.String(reg.ClientID), ClientSecret: aws.String(reg.ClientSecret),
		GrantType: aws.String(deviceGrantType), DeviceCode: aws.String(deviceCode),
	})
	if err != nil {
		return Tokens{}, classify("create-token", err)
	}
	if aws.ToString(out.AccessToken) == "" || out.ExpiresIn <= 0 {
		return Tokens{}, &Error{Kind: KindUnreachable, Op: "create-token", Code: "unusable response"}
	}
	return Tokens{
		AccessToken: aws.ToString(out.AccessToken), RefreshToken: aws.ToString(out.RefreshToken),
		ExpiresIn: time.Duration(out.ExpiresIn) * time.Second,
	}, nil
}
