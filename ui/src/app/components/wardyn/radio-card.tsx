/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { ChevronRight } from "lucide-react";
import { RadioGroup, RadioGroupItem } from "../ui/radio-group";
import { cn } from "../ui/utils";

type Layout = "card" | "row";
const LayoutContext = React.createContext<Layout>("card");

/**
 * One radiogroup for RadioCard (layout "card") and ChoiceRow (layout "row", the workload
 * chooser). Arrow keys rove; Radix owns selection and focus.
 */
export function RadioCardGroup({
  value,
  onValueChange,
  name,
  "aria-labelledby": labelledBy,
  "aria-label": ariaLabel,
  layout = "card",
  className,
  children,
}: {
  value: string;
  onValueChange: (value: string) => void;
  name: string;
  /** The group's name: a visible label's id, or (when there is no visible label) the text itself. One is required. */
  "aria-labelledby"?: string;
  "aria-label"?: string;
  layout?: Layout;
  className?: string;
  children: React.ReactNode;
}) {
  return (
    <LayoutContext.Provider value={layout}>
      <RadioGroup
        name={name}
        value={value}
        onValueChange={onValueChange}
        aria-labelledby={labelledBy}
        aria-label={ariaLabel}
        className={cn(layout === "row" ? "gap-2" : "gap-3", className)}
      >
        {children}
      </RadioGroup>
    </LayoutContext.Provider>
  );
}

/**
 * An unavailable card is disabled, hatched, and says why in visible text that the radio
 * also carries as its description (never title alone: CONSOLE-RULES §8).
 */
export function RadioCard({
  value,
  title,
  description,
  meta,
  badge,
  unavailable,
}: {
  value: string;
  title: string;
  description?: string;
  meta?: React.ReactNode;
  badge?: React.ReactNode;
  unavailable?: { reason: string };
}) {
  const layout = React.useContext(LayoutContext);
  const uid = React.useId();
  const ids = { title: `${uid}-title`, desc: `${uid}-desc`, meta: `${uid}-meta`, badge: `${uid}-badge`, reason: `${uid}-reason` };
  const describedBy = [
    description && ids.desc,
    meta && ids.meta,
    badge && ids.badge,
    unavailable && ids.reason,
  ]
    .filter(Boolean)
    .join(" ");
  const quiet = unavailable ? "text-muted-foreground" : "text-foreground";
  return (
    <label
      className={cn(
        "flex gap-3 rounded-lg border bg-card p-3 text-left transition-colors",
        "has-[[data-state=checked]]:border-primary has-[[data-state=checked]]:bg-primary/10",
        "has-[button:focus-visible]:border-ring has-[button:focus-visible]:ring-[3px] has-[button:focus-visible]:ring-ring",
        unavailable ? "hatch-unavailable cursor-not-allowed" : "cursor-pointer hover:bg-accent has-[[data-state=checked]]:hover:bg-primary/10",
      )}
    >
      <RadioGroupItem
        value={value}
        disabled={!!unavailable}
        aria-labelledby={ids.title}
        aria-describedby={describedBy || undefined}
        className="mt-0.5 focus-visible:ring-0 disabled:opacity-100"
      />
      <span className="flex min-w-0 flex-1 flex-col gap-1">
        <span className="flex flex-wrap items-center gap-2">
          <span id={ids.title} className={cn("text-sm font-medium", quiet)}>
            {title}
          </span>
          {badge && <span id={ids.badge}>{badge}</span>}
        </span>
        {description && (
          <span id={ids.desc} className="text-xs leading-snug text-muted-foreground">
            {description}
          </span>
        )}
        {meta && (
          <span id={ids.meta} className="text-xs text-muted-foreground">
            {meta}
          </span>
        )}
        {unavailable && (
          <span id={ids.reason} className="text-xs text-muted-foreground">
            {unavailable.reason}
          </span>
        )}
      </span>
      {layout === "row" && <ChevronRight aria-hidden="true" className="mt-0.5 size-4 shrink-0 self-center text-muted-foreground" />}
    </label>
  );
}

/** The row layout under its design-system name; one implementation. */
export const ChoiceRow = RadioCard;

/**
 * A compact choice card for a short list of options: a title, an optional hint, no dot. The selected card is
 * tinted and bordered; a disabled one is dimmed. Put these in a RadioCardGroup, which makes the set one radiogroup.
 */
export function RadioOption({
  value,
  title,
  hint,
  disabled,
  className,
}: {
  value: string;
  title: React.ReactNode;
  hint?: React.ReactNode;
  disabled?: boolean;
  className?: string;
}) {
  return (
    <RadioGroupItem
      variant="plain"
      value={value}
      disabled={disabled}
      className={cn(
        "rounded-lg border border-border p-2.5 text-left transition-colors hover:border-border-strong",
        "data-[state=checked]:border-primary data-[state=checked]:bg-primary/10",
        "outline-none focus-visible:ring-[3px] focus-visible:ring-ring",
        "disabled:cursor-not-allowed disabled:opacity-50 disabled:hover:border-border",
        className,
      )}
    >
      <div className="text-sm font-medium text-foreground">{title}</div>
      {hint && <div className="mt-1 text-xs leading-snug text-muted-foreground">{hint}</div>}
    </RadioGroupItem>
  );
}
