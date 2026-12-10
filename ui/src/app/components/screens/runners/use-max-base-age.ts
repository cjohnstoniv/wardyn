/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { useQuery } from "@tanstack/react-query";
import { health } from "../../../lib/api/health";
import { queryClient } from "../../../lib/query-client";

/**
 * The organisation's maximum macOS base age in days (site config `macos_vm.max_base_age_days`), read once and
 * only when `enabled` (some runner sends macOS VM caps). Absent while unread or unreadable: no maximum.
 */
export function useMaxBaseAgeDays(enabled: boolean): number | undefined {
  const readId = React.useId();
  const key = React.useMemo(() => ["site-config", "max-base-age", readId], [readId]);
  // A site that sets no maximum answers null, since a query holds no undefined.
  const read = useQuery(
    { queryKey: key, enabled, queryFn: () => health.getSiteConfig().then((sc) => sc.macos_vm?.max_base_age_days ?? null) },
    queryClient,
  );
  return read.data ?? undefined;
}
