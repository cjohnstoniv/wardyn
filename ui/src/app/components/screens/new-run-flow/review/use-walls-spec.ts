/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { useQuery } from "@tanstack/react-query";
import { walls as wallsApi, type PersonalWallsSpec } from "../../../../lib/api/walls";
import { queryClient } from "../../../../lib/query-client";

/** The person's own walls, to name a host they leave out; a caller with none (or no way to read them) gets undefined. */
export function useWallsSpec(): PersonalWallsSpec | undefined {
  const readId = React.useId();
  const key = React.useMemo(() => ["walls", "personal-spec", readId], [readId]);
  const read = useQuery({ queryKey: key, queryFn: () => wallsApi.get().then((w) => w.spec) }, queryClient);
  return read.data;
}
