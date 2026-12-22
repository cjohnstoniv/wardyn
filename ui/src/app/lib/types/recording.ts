/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Asciicast recording shapes — fed to the terminal player.
export interface AsciicastHeader {
  version: number;
  width: number;
  height: number;
  title?: string;
}
export type AsciicastEvent = [number, "o", string];
export interface Recording {
  run_id: string;
  header: AsciicastHeader;
  events: AsciicastEvent[];
  /** Raw asciicast v2 text, fed verbatim to asciinema-player for true terminal
   *  emulation (escape sequences interpreted, not printed). */
  cast: string;
  /** The recording's key (the run id, or the composite key of an attach session), so a download can fetch the whole of it. */
  key?: string;
  /** True when `cast` is only the first part of the recording (the preview cap): `events` counts that part alone. */
  truncated?: boolean;
}
