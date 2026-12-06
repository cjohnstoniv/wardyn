// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/api"
	"github.com/cjohnstoniv/wardyn/internal/cliutil"
	"github.com/cjohnstoniv/wardyn/internal/entra"
	"github.com/cjohnstoniv/wardyn/internal/imageadmit"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// registryAuthFileEnv names a Docker config.json-shaped file of registry credentials for image admission's
// registry reads. Unset means anonymous reads. A file, never a value, keeps the credential out of the
// process environment.
const registryAuthFileEnv = "WARDYN_REGISTRY_AUTH_FILE"

// newImageRegistry is the registry client image admission reads through. The auth file is read now: one
// that cannot be read or parsed, or that names a credential helper (wardynd never runs one), refuses to
// start rather than failing every later check; the client re-reads it on change after that. The transport
// is http.DefaultTransport as installBootTransport left it, so a registry read keeps WARDYN_TRUSTED_CA_FILE's
// roots and the daemon's forward proxy. Building it makes no request: wardynd reads a registry only to check
// a run's image, which happens only while images.admission is on or a governance profile requires a signer.
func newImageRegistry(getenv func(string) string) (*imageadmit.RegistryClient, error) {
	auth, err := registryAuthFile(getenv)
	if err != nil {
		return nil, err
	}
	return registryClient(auth), nil
}

func registryAuthFile(getenv func(string) string) (*imageadmit.AuthFile, error) {
	auth := imageadmit.NewAuthFile(getenv(registryAuthFileEnv))
	if err := auth.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", registryAuthFileEnv, err)
	}
	return auth, nil
}

func registryClient(auth imageadmit.CredentialSource) *imageadmit.RegistryClient {
	base, _ := http.DefaultTransport.(*http.Transport)
	return imageadmit.NewRegistryClient(imageadmit.RegistryOptions{Base: base, Auth: auth})
}

// newProofRegistry is newImageRegistry for the proxy image proof alone. When image is on an Azure Container
// Registry (<name>.azurecr.io) and WARDYN_AZURE_TENANT_ID, WARDYN_AZURE_CLIENT_ID and a federated token file
// (WARDYN_AZURE_FEDERATED_TOKEN_FILE, else the webhook's AZURE_FEDERATED_TOKEN_FILE) are set, whatever the secret
// store, image's repository is read with that workload identity (imageadmit.ACRIdentity) if the auth file has no
// entry for the registry. Image admission's client never carries the identity.
func newProofRegistry(image string, getenv func(string) string) (*imageadmit.RegistryClient, error) {
	auth, err := registryAuthFile(getenv)
	if err != nil {
		return nil, err
	}
	tenant, clientID := getenv("WARDYN_AZURE_TENANT_ID"), getenv("WARDYN_AZURE_CLIENT_ID")
	tokenFile := cmp.Or(getenv("WARDYN_AZURE_FEDERATED_TOKEN_FILE"), getenv("AZURE_FEDERATED_TOKEN_FILE"))
	if tenant == "" || clientID == "" || tokenFile == "" {
		return registryClient(auth), nil
	}
	var authority *url.URL
	id, ok := imageadmit.NewACRIdentity(auth, image, tenant, func(ctx context.Context) (string, time.Duration, error) {
		b, err := cliutil.ReadSecretFile("WARDYN_AZURE_FEDERATED_TOKEN_FILE", tokenFile)
		if err != nil {
			return "", 0, err
		}
		assertion, err := entra.Assertion(b, tokenFile)
		if err != nil {
			return "", 0, err
		}
		// http.DefaultClient rides installBootTransport's transport; each proof attempt's context bounds the call.
		return entra.Exchange(ctx, http.DefaultClient, authority, tenant, clientID, imageadmit.ACRScope, assertion)
	})
	if !ok {
		// Not an Azure Container Registry image, or one the auth file has a credential for: the identity settings
		// are not used, so they are not checked either.
		return registryClient(auth), nil
	}
	if strings.ContainsAny(tenant, "/?#") {
		return nil, fmt.Errorf("WARDYN_AZURE_TENANT_ID %q is not a tenant id", tenant)
	}
	authority, err = url.Parse(strings.TrimRight(cmp.Or(getenv("WARDYN_AZURE_AUTHORITY_HOST"), "https://login.microsoftonline.com"), "/"))
	if err != nil || authority.Scheme != "https" || authority.Host == "" {
		return nil, fmt.Errorf("WARDYN_AZURE_AUTHORITY_HOST %q is not an https URL", getenv("WARDYN_AZURE_AUTHORITY_HOST"))
	}
	slog.Info("wardynd: the proxy image's Azure Container Registry repository is read with the pod's workload identity when the registry auth file has no entry for it", slog.String("image", image))
	return registryClient(id), nil
}

// newImageAdmitter is the check run create and queue start ask, one per replica, so verdicts are kept per
// replica. It is built whatever the site setting: images.admission is read on each check, and a governance
// profile can require a signer while the site mode is off.
func newImageAdmitter(getenv func(string) string) (api.ImageAdmitter, error) {
	reg, err := newImageRegistry(getenv)
	if err != nil {
		return nil, err
	}
	return imageAdmitter{imageadmit.NewAdmitter(reg, imageadmit.AdmitterOptions{})}, nil
}

// imageAdmitter is api.ImageAdmitter over imageadmit: the site block is compiled for each check.
type imageAdmitter struct{ *imageadmit.Admitter }

func (imageAdmitter) Require(a *types.SiteImageAdmission, ref string, site bool, profile []string) (imageadmit.Requirements, *imageadmit.Verdict, error) {
	p, err := imageadmit.Compile(imageadmit.SiteConfig(a), imageadmit.Options{})
	if err != nil {
		return imageadmit.Requirements{}, nil, err
	}
	req, v := p.Require(ref, site, profile)
	return req, v, nil
}
