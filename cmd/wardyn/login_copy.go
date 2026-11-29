// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

// Terminal copy of `wardyn login`, `whoami` and `logout`, and of the loopback page the browser lands on: every
// line they print is here, so a copy change is one edit. Errors carry no "wardyn: " prefix; main adds it.
const (
	// login, through the browser (board ATT1-Terminal).
	copyOpening    = "Opening %s in your browser."                                                            // the approve URL
	copyCheckCode  = "Your code: %s. Check that the page shows it, or type it there if the page asks for it." // the user code
	copySignedIn   = "Signed in to %s as %s on %s"                                                            // host, person, computer
	copyWhoUnknown = "you"                                                                                    // the person, when GET /api/v1/me did not answer

	// login --no-browser (paste-back).
	copyPasteOpen   = "Open %s in a browser on any computer."
	copyPastePrompt = "Paste the code the page shows: "

	// login --admin.
	copyAdminFirst    = "Admin access needs a CLI sign-in on this computer: signing in first."
	copyAdminSignedIn = "Admin access to %s as %s until %s. It does not refresh." // host, person, local time

	// A login that replaces this computer's sign-in could not sign the old one out (stderr; login succeeds).
	copyPreviousNotEnded = "wardyn: the sign-in this one replaces could not be signed out (%v); it ends on its own, or sign it out in Settings → Signed-in CLIs"

	// A login that moved the sign-in to the other store could not delete the old store's item (stderr; login
	// succeeds): the keychain or the file's path, then the delete's error.
	copyPreviousNotRemoved = "wardyn: signed in, but the previous sign-in is still stored in %s and could not be removed: %v"

	// A login over a CLI profile it could not read, whose sign-in goes to the file: that profile may have named
	// the keychain, which is not read then (login.previous); the next login to the keychain reads it and signs
	// out what it holds (stderr; login succeeds).
	copyKeychainNotRead = "wardyn: the CLI profile could not be read and the keychain was not read, so an earlier sign-in it may hold was not signed out; the next `wardyn login` that can reach the keychain signs it out, or sign it out in Settings → Signed-in CLIs"

	// How a damaged item's read error ends (cli_session.go), and what replaces that ending in a line printed
	// once the item is replaced or removed (readCause).
	errDamagedAdvice = " is damaged: run `wardyn login` again"
	copyWasDamaged   = " was damaged"

	// A login whose write waited on another command's lock too long, and a step-up whose session changed.
	errStoreBusy  = "another wardyn command held the CLI sign-in for %s too long; run `wardyn login` again"
	errStepUpLost = "the CLI sign-in for %s changed while the browser was open: run `wardyn login --admin` again"

	// The file store, on stderr at login: the path, and types.CLIFileStoreSessionCap in words.
	copyFileStore = "wardyn: this computer has no keychain, so the sign-in is kept in %s, which only you can read, and lasts at most %s"

	// The loopback page (boards MATT2-Approve, MATT2-States).
	pageTitle       = "Wardyn CLI"
	pageSignedIn    = "Signed in. You can close this tab and go back to your terminal."
	pageDeniedTitle = "Denied"
	pageDeniedBody  = "Nothing was signed in. You can close this tab."
	pageFailed      = "The sign-in did not finish. Go back to your terminal."

	// login errors.
	errDenied           = "the sign-in was denied in the browser; nothing was saved"
	errNoBrowserNoPaste = "this computer has no browser and your organisation has not turned on sign-in without one (WARDYN_CLI_PASTE_SIGN_IN): sign in on a computer with a browser, or set WARDYN_TOKEN"
	errNoBrowserPaste   = "this computer has no browser: run `wardyn login --no-browser`"
	errNoCallbackPaste  = "the browser did not come back to the CLI within 5 minutes: run `wardyn login --no-browser`"
	errNoCallback       = "the browser did not come back to the CLI within 5 minutes: sign in on a computer with a browser, or set WARDYN_TOKEN"
	errNoPasteMode      = "your organisation has not turned on sign-in without a browser (WARDYN_CLI_PASTE_SIGN_IN): sign in on a computer with a browser, or set WARDYN_TOKEN"
	errOtherOrigin      = "this organisation signs CLIs in at %s, not %s: run `wardyn login %s`" // its origin, the URL given, its origin
	errNoCode           = "no code was pasted; nothing was saved"
	errNoOrg            = "name your organisation: `wardyn login <url>`"
	errUnreachable      = "saved %s, but could not reach it to sign in: %v"

	// A stored sign-in that can no longer renew. The reason is one of the endReason* values.
	errSessionEnded    = "the CLI sign-in for %s has ended (%s): run `wardyn login` to sign in again"
	endReasonExpired   = "it reached the end of its lifetime"
	endReasonIdle      = "it went unused past its idle lifetime"
	endReasonSignedOut = "it was signed out, under Settings → Signed-in CLIs or with `wardyn logout`"
	endReasonServer    = "the server refused to renew it: %s" // the server's reason code, for an end it does not name (a revoke, a cut, a deactivation, a reuse)
	errRenewBusy       = "another wardyn command is renewing the CLI sign-in for %s; retry in a moment"
	errRenew           = "could not renew the CLI sign-in for %s: %v"
	hintStoredRefused  = "the CLI sign-in's token was refused: run `wardyn whoami`, or `wardyn login` to sign in again"

	// A running command whose stored sign-in was signed out or replaced while it ran (errSessionChanged).
	errSessionChangedText = "this computer's CLI sign-in changed while the command ran (signed out, or replaced by another `wardyn login`): the command stopped rather than go on under another sign-in or none; what it already sent stands (a started run keeps running); check `wardyn whoami` before you go on"

	// whoami (board ATT1-Terminal frame 5).
	copyRoleUser   = "user; admin commands need `wardyn login --admin`"
	copyRoleAdmin  = "%s; admin access ends in %s"
	copyWhoStore   = "%s · session ends in %s · idle end in %s" // store, durations
	copyWhoToken   = "token from %s"                            // --token, WARDYN_ADMIN_TOKEN or WARDYN_TOKEN
	errNotSignedIn = "not signed in to %s: run `wardyn login`"

	// The version notice, on stderr (design 11.7; board ATT1-Terminal frame 5): this CLI, the URL, the server.
	copyNoticeServerNewer = "this CLI is %s and %s runs %s: update with the line under Get the CLI"
	copyNoticeServerOlder = "this CLI is %s and %s runs %s, an older release: if a command is refused, install the matching CLI with the line under Get the CLI"

	// logout.
	copyLoggedOut   = "Signed out of %s on this computer."
	copyNotSignedIn = "Not signed in to %s."
	errLogoutServer = "signed out on this computer, but %s did not end the session (%v): sign it out in Settings → Signed-in CLIs"
)
