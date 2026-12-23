"use client";

import * as React from "react";
import * as RadioGroupPrimitive from "@radix-ui/react-radio-group";
import { CircleIcon } from "lucide-react";

import { cn } from "./utils";

// Radix moves the checked item with the arrow keys; Home and End move focus only. A group here also checks the
// item Home or End lands on, so every group in the console answers all of those keys the same way. The ref is
// raised on the key press and read by the item that receives focus.
const HomeEndContext = React.createContext<React.MutableRefObject<boolean> | null>(null);

// The one radio that Tab reaches: the checked one, or the first enabled one when none is checked. Radix makes the
// group's own element a Tab stop that hands focus to the checked radio, which is wrong when the group also holds
// other buttons (a Tab skips them, and Shift+Tab from one bounces back to the group). Giving the radio the tab
// stop and the group none keeps Tab and Shift+Tab in plain DOM order, as native radios behave.
const TabStopContext = React.createContext<string | null>(null);

function useTabStop(rootRef: React.RefObject<HTMLElement | null>) {
  const [tabStop, setTabStop] = React.useState<string | null>(null);
  // After every commit, on purpose with no dependency list: a radio's checked or disabled state may have changed
  // in any render, and setting the state to the value it already holds renders nothing.
  // eslint-disable-next-line react-hooks/exhaustive-deps
  React.useLayoutEffect(() => {
    const radios = Array.from(rootRef.current?.querySelectorAll<HTMLButtonElement>('[role="radio"]') ?? []);
    const enabled = radios.filter((r) => !r.disabled && r.getAttribute("aria-disabled") !== "true");
    const pick = enabled.find((r) => r.getAttribute("aria-checked") === "true") ?? enabled[0];
    setTabStop(pick ? pick.value : null);
  });
  return tabStop;
}

function RadioGroup({
  className,
  onKeyDownCapture,
  onKeyUp,
  ...props
}: React.ComponentProps<typeof RadioGroupPrimitive.Root>) {
  const homeEnd = React.useRef(false);
  const rootRef = React.useRef<HTMLDivElement>(null);
  const tabStop = useTabStop(rootRef);
  return (
    <HomeEndContext.Provider value={homeEnd}>
      <TabStopContext.Provider value={tabStop}>
        <RadioGroupPrimitive.Root
          ref={rootRef}
          data-slot="radio-group"
          {...(tabStop !== null ? { tabIndex: -1 } : {})}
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
      </TabStopContext.Provider>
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
  const tabStop = React.useContext(TabStopContext);
  const focusProps = {
    ...(tabStop !== null ? { tabIndex: tabStop === props.value ? 0 : -1 } : {}),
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
