"use client";

import * as React from "react";
import * as RadioGroupPrimitive from "@radix-ui/react-radio-group";
import { CircleIcon } from "lucide-react";

import { cn } from "./utils";

// Radix moves the checked item with the arrow keys; Home and End move focus only. A group here also checks the
// item Home or End lands on, so every group in the console answers all of those keys the same way. The ref is
// raised on the key press and read by the item that receives focus.
const HomeEndContext = React.createContext<React.MutableRefObject<boolean> | null>(null);

function RadioGroup({
  className,
  onKeyDownCapture,
  onKeyUp,
  ...props
}: React.ComponentProps<typeof RadioGroupPrimitive.Root>) {
  const homeEnd = React.useRef(false);
  return (
    <HomeEndContext.Provider value={homeEnd}>
      <RadioGroupPrimitive.Root
        data-slot="radio-group"
        className={cn("grid gap-3", className)}
        onKeyDownCapture={(e) => {
          onKeyDownCapture?.(e);
          // Only a key pressed on one of the radios, not on a control that bubbles up through a portal.
          if ((e.key === "Home" || e.key === "End") && (e.target as HTMLElement).getAttribute("role") === "radio") {
            homeEnd.current = true;
          }
        }}
        onKeyUp={(e) => {
          onKeyUp?.(e);
          homeEnd.current = false;
        }}
        {...props}
      />
    </HomeEndContext.Provider>
  );
}

/**
 * `variant="dot"` (the default) is the round radio. `variant="plain"` is the same Radix item with no dot and no
 * styling of its own: the caller's className (or an asChild Button) supplies the look of a pill, row or card, and
 * Enter presses it as it would a button.
 */
function RadioGroupItem({
  className,
  variant = "dot",
  onFocus,
  onKeyDown,
  children,
  ...props
}: React.ComponentProps<typeof RadioGroupPrimitive.Item> & { variant?: "dot" | "plain" }) {
  const homeEnd = React.useContext(HomeEndContext);
  const focusProps = {
    onFocus: (e: React.FocusEvent<HTMLButtonElement>) => {
      onFocus?.(e);
      if (homeEnd?.current) {
        homeEnd.current = false;
        e.currentTarget.click();
      }
    },
  };
  if (variant === "plain") {
    // A plain item stands in for a button, and a button answers Enter; Radix's own item does not.
    const enterProps = {
      onKeyDown: (e: React.KeyboardEvent<HTMLButtonElement>) => {
        onKeyDown?.(e);
        if (e.key === "Enter" && e.target === e.currentTarget && !e.defaultPrevented) e.currentTarget.click();
      },
    };
    return (
      <RadioGroupPrimitive.Item data-slot="radio-group-item" className={className} {...focusProps} {...enterProps} {...props}>
        {children}
      </RadioGroupPrimitive.Item>
    );
  }
  return (
    <RadioGroupPrimitive.Item
      data-slot="radio-group-item"
      className={cn(
        "border-input text-primary focus-visible:border-ring focus-visible:ring-ring aria-invalid:ring-destructive/20 dark:aria-invalid:ring-destructive/40 aria-invalid:border-destructive dark:bg-input/30 aspect-square size-4 shrink-0 rounded-full border shadow-xs transition-[color,box-shadow] outline-none focus-visible:ring-[3px] disabled:cursor-not-allowed disabled:opacity-50",
        className,
      )}
      {...focusProps}
      onKeyDown={onKeyDown}
      {...props}
    >
      <RadioGroupPrimitive.Indicator
        data-slot="radio-group-indicator"
        className="relative flex items-center justify-center"
      >
        <CircleIcon className="fill-primary absolute top-1/2 left-1/2 size-2 -translate-x-1/2 -translate-y-1/2" />
      </RadioGroupPrimitive.Indicator>
    </RadioGroupPrimitive.Item>
  );
}

export { RadioGroup, RadioGroupItem };
