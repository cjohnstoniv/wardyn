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

// acrIdentityHostsEnv lists the Azure Container Registries (<name>.azurecr.io) image admission reads with wardynd's
// workload identity, for any repository the auth file has no entry for. Unset means no registry is.
const acrIdentityHostsEnv = "WARDYN_REGISTRY_ACR_IDENTITY_HOSTS"

// newImageRegistry is the registry client image admission reads through. The auth file is read now: one
// that cannot be read or parsed, or that names a credential helper (wardynd never runs one), refuses to
// start rather than failing every later check; the client re-reads it on change after that. The transport
// is http.DefaultTransport as installBootTransport left it, so a registry read keeps WARDYN_TRUSTED_CA_FILE's
// roots and the daemon's forward proxy. Building it makes no request: wardynd reads a registry only to check
// a run's image, which happens only while images.admission is on or a governance profile requires a signer.
// When WARDYN_REGISTRY_ACR_IDENTITY_HOSTS lists Azure Container Registries, a repository on one that the auth file
// has no entry for is read with the pod's workload identity; the Azure settings are then required at start.
func newImageRegistry(getenv func(string) string) (*imageadmit.RegistryClient, error) {
	auth, err := imageRegistryAuth(getenv)
	if err != nil {
		return nil, err
	}
	return registryClient(auth), nil
}

// imageRegistryAuth is the credential source image admission reads through: the auth file alone, or, when
// WARDYN_REGISTRY_ACR_IDENTITY_HOSTS lists registries, the auth file with the workload identity for those hosts.
func imageRegistryAuth(getenv func(string) string) (imageadmit.CredentialSource, error) {
	auth, err := registryAuthFile(getenv)
	if err != nil {
		return nil, err
	}
	hosts := acrIdentityHosts(getenv(acrIdentityHostsEnv))
	if len(hosts) == 0 {
		return auth, nil
	}
	entraToken, tenant, ok := azureEntraToken(getenv)
	if !ok {
		return nil, fmt.Errorf("%s needs WARDYN_AZURE_TENANT_ID, WARDYN_AZURE_CLIENT_ID and a federated token file (WARDYN_AZURE_FEDERATED_TOKEN_FILE or AZURE_FEDERATED_TOKEN_FILE)", acrIdentityHostsEnv)
	}
	ids, err := imageadmit.NewACRRegistries(auth, hosts, tenant, entraToken)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", acrIdentityHostsEnv, err)
	}
	slog.Info("wardynd: image signature checks read these Azure Container Registries with the pod's workload identity when the registry auth file has no entry for them", slog.Any("hosts", hosts))
	return ids, nil
}

// acrIdentityHosts is the comma list in s, each entry trimmed and empty ones dropped.
func acrIdentityHosts(s string) []string {
	var hosts []string
	for _, h := range strings.Split(s, ",") {
		if h = strings.TrimSpace(h); h != "" {
			hosts = append(hosts, h)
		}
	}
	return hosts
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
// store, image's repository is read with that workload identity (imageadmit.ACRIdentity) on each read the auth
// file then has no entry for. The tenant and authority are checked when the identity is first used, so settings
// no read uses never stop the proof. Image admission's client carries it only for the hosts
// WARDYN_REGISTRY_ACR_IDENTITY_HOSTS lists (newImageRegistry).
func newProofRegistry(image string, getenv func(string) string) (*imageadmit.RegistryClient, error) {
	auth, err := registryAuthFile(getenv)
	if err != nil {
		return nil, err
	}
	entraToken, tenant, ok := azureEntraToken(getenv)
	if !ok {
		return registryClient(auth), nil
	}
	id, ok := imageadmit.NewACRIdentity(auth, image, tenant, entraToken)
	if !ok {
		return registryClient(auth), nil
	}
	slog.Info("wardynd: the proxy image's Azure Container Registry repository is read with the pod's workload identity when the registry auth file has no entry for it", slog.String("image", image))
	return registryClient(id), nil
}

// azureEntraToken is the exchange of wardynd's Azure workload identity for an Entra token for the registry scope
// (imageadmit.ACRScope), and the tenant. ok is false when WARDYN_AZURE_TENANT_ID, WARDYN_AZURE_CLIENT_ID or the
// federated token file (WARDYN_AZURE_FEDERATED_TOKEN_FILE, else the webhook's AZURE_FEDERATED_TOKEN_FILE) is
// missing. The tenant and authority are checked when the exchange is first used, so settings no read uses never
// stop wardynd.
func azureEntraToken(getenv func(string) string) (entraToken func(context.Context) (string, time.Duration, error), tenant string, ok bool) {
	tenant, clientID := getenv("WARDYN_AZURE_TENANT_ID"), getenv("WARDYN_AZURE_CLIENT_ID")
	tokenFile := cmp.Or(getenv("WARDYN_AZURE_FEDERATED_TOKEN_FILE"), getenv("AZURE_FEDERATED_TOKEN_FILE"))
	if tenant == "" || clientID == "" || tokenFile == "" {
		return nil, "", false
	}
	authorityHost := cmp.Or(getenv("WARDYN_AZURE_AUTHORITY_HOST"), "https://login.microsoftonline.com")
	return func(ctx context.Context) (string, time.Duration, error) {
		if strings.ContainsAny(tenant, "/?#") {
			return "", 0, fmt.Errorf("WARDYN_AZURE_TENANT_ID %q is not a tenant id", tenant)
		}
		authority, err := url.Parse(strings.TrimRight(authorityHost, "/"))
		if err != nil || authority.Scheme != "https" || authority.Host == "" {
			return "", 0, fmt.Errorf("WARDYN_AZURE_AUTHORITY_HOST %q is not an https URL", authorityHost)
		}
		b, err := cliutil.ReadSecretFile("WARDYN_AZURE_FEDERATED_TOKEN_FILE", tokenFile)
		if err != nil {
			return "", 0, err
		}
		assertion, err := entra.Assertion(b, tokenFile)
		if err != nil {
			return "", 0, err
		}
		// http.DefaultClient rides installBootTransport's transport; each attempt's context bounds the call.
		return entra.Exchange(ctx, http.DefaultClient, authority, tenant, clientID, imageadmit.ACRScope, assertion)
	}, tenant, true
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
