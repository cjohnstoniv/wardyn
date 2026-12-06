// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"

	"github.com/cjohnstoniv/wardyn/internal/api"
)

// previewDomainUnderConsoleWarning is the boot warning for a preview domain at or under the console's host: a
// page served there can set cookies the console receives (docs/UI-SANDBOXES.md, Where the UI origin sits). The
// same test backs the /setup/status row preview_domain (api.PreviewDomainUnderConsole). Only a gateway that is on
// has a preview domain; boot goes on, as for the gateway's other posture warnings.
func previewDomainUnderConsoleWarning(uiListen, advertise, originTemplate, redirectURL string) string {
	if uiListen == "" {
		return ""
	}
	preview, console, under := api.PreviewDomainUnderConsole(redirectURL, advertise, originTemplate)
	if !under {
		return ""
	}
	return fmt.Sprintf("wardynd: the UI-sandbox gateway serves previews from %q, which is the console's own host %q (from WARDYN_OIDC_REDIRECT_URL) or a subdomain of it, "+
		"so a page served there can set cookies the console receives; serve previews from their own domain that is not under the console's host "+
		"(WARDYN_UI_SANDBOX_ORIGIN_TEMPLATE or WARDYN_UI_SANDBOX_ADVERTISE)", preview, console)
}
