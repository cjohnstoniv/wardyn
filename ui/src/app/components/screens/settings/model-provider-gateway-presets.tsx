/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { PROVIDER_EDITOR } from "../../../lib/model-providers-copy";
import { Button } from "../../ui/button";
import { Field } from "../../wardyn/form-primitives";
import { RadioGroup, RadioGroupItem } from "../../ui/radio-group";
import { PRESET_IDS, type PresetId } from "./model-provider-presets";

// "Start from a gateway": the same segmented radio group as How people sign in. A press prefills (the editor
// applies it); the pressed chip is editor state only, never saved or sent.
export function GatewayPresets({ value, onPick }: { value: PresetId | null; onPick: (id: PresetId) => void }) {
  return (
    <Field label={PROVIDER_EDITOR.PRESET_LABEL} hint={PROVIDER_EDITOR.PRESET_HINT}>
      {/* No onValueChange: a press on the chip that is already chosen applies its preset again, so the click is the
          one signal, and Radix clicks the chip an arrow key lands on. */}
      <RadioGroup aria-label={PROVIDER_EDITOR.PRESET_LABEL} value={value ?? ""} className="flex flex-wrap gap-2">
        {PRESET_IDS.map((id) => (
          <RadioGroupItem key={id} variant="plain" value={id} asChild>
            <Button type="button" size="sm" variant={value === id ? "secondary" : "outline"} onClick={() => onPick(id)}>
              {PROVIDER_EDITOR.PRESET[id]}
            </Button>
          </RadioGroupItem>
        ))}
      </RadioGroup>
    </Field>
  );
}
