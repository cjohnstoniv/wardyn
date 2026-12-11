/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The confirm Save opens when Local MCP servers goes from Enforced to Off: it
// says what Off refuses, counted when it opens. A count still pending, or one
// that failed, warns and never blocks: Turn off is enabled in every state.
import * as React from "react";
import { health } from "../../../lib/api/health";
import type { LocalMcpUsage } from "../../../lib/types";
import {
  AlertDialog,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "../../ui/alert-dialog";
import { Button } from "../../ui/button";
import { COMPONENTS_ADMIN as T } from "../../wardyn/copy/components-admin";

type Count = { state: "pending" } | { state: "failed" } | { state: "ready"; usage: LocalMcpUsage };

// The lines to list: only a count above 0 gets one.
function linesOf(u: LocalMcpUsage): string[] {
  return [
    u.templates.count > 0 && T.LOCAL_MCP_OFF_TEMPLATES(u.templates.count, u.templates.names),
    u.org_components > 0 && T.LOCAL_MCP_OFF_ORG_COMPONENTS(u.org_components),
    u.personal_components > 0 && T.LOCAL_MCP_OFF_PERSONAL_COMPONENTS(u.personal_components),
  ].filter((l): l is string => !!l);
}

export function LocalMcpOffConfirm({ open, onCancel, onConfirm }: { open: boolean; onCancel: () => void; onConfirm: () => void }) {
  const [count, setCount] = React.useState<Count>({ state: "pending" });
  React.useEffect(() => {
    if (!open) return;
    let current = true;
    setCount({ state: "pending" });
    health
      .getLocalMcpUsage()
      .then((usage) => current && setCount({ state: "ready", usage }))
      .catch(() => current && setCount({ state: "failed" }));
    return () => {
      current = false;
    };
  }, [open]);

  const lines = count.state === "ready" ? linesOf(count.usage) : [];
  const items = count.state === "ready" ? count.usage.templates.count + count.usage.org_components + count.usage.personal_components : 0;
  // Nothing counted: no "each is refused", only that remote servers are not affected.
  const closing =
    count.state === "ready" && items === 0 ? T.LOCAL_MCP_OFF_REMOTE_NOTE : items === 1 ? T.LOCAL_MCP_OFF_REFUSED_ONE : T.LOCAL_MCP_OFF_REFUSED_EACH;
  return (
    <AlertDialog open={open} onOpenChange={(o) => !o && onCancel()}>
      <AlertDialogContent className="sm:max-w-md">
        <AlertDialogHeader>
          <AlertDialogTitle>{T.LOCAL_MCP_OFF_TITLE}</AlertDialogTitle>
          <AlertDialogDescription asChild>
            <div className="space-y-3">
              <p>{T.LOCAL_MCP_OFF_BODY}</p>
              {count.state === "pending" && <p role="status">{T.LOCAL_MCP_OFF_COUNTING}</p>}
              {count.state === "failed" && <p role="status">{T.LOCAL_MCP_OFF_COUNT_FAILED}</p>}
              {lines.length > 0 && (
                <ul className="space-y-1 rounded-lg border border-border p-3 text-body text-foreground">
                  {lines.map((l) => (
                    <li key={l}>{l}</li>
                  ))}
                </ul>
              )}
              <p>{closing}</p>
            </div>
          </AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter>
          <AlertDialogCancel asChild>
            <Button variant="ghost">{T.LOCAL_MCP_OFF_CANCEL}</Button>
          </AlertDialogCancel>
          <Button variant="destructive" onClick={onConfirm}>
            {T.LOCAL_MCP_OFF_CONFIRM}
          </Button>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  );
}
