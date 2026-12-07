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
		"so a page served there shares the console's cookie scope and can set cookies the console receives; serve previews from a sibling host of the console instead, "+
		"the same scheme and registrable domain, such as run-{run}.ui.example.com for a console at wardyn.example.com (WARDYN_UI_SANDBOX_ORIGIN_TEMPLATE)", preview, console)
}
