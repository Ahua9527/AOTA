import * as SwitchPrimitive from '@radix-ui/react-switch'
import { joinClasses } from '../lib/format'

/** Accessible tactile switch powered by Radix Switch. */
export function Switch({
  checked, onChange, disabled, label, description,
}: {
  checked: boolean
  onChange: (next: boolean) => void
  disabled?: boolean
  label: string
  description?: string
}) {
  return (
    <div className={joinClasses('switch-row', disabled && 'switch-row--disabled')}>
      <span className="switch-copy" onClick={() => { if (!disabled) onChange(!checked) }}>
        <span className="switch-label">{label}</span>
        {description ? <span className="switch-desc">{description}</span> : null}
      </span>
      <SwitchPrimitive.Root
        checked={checked}
        disabled={disabled}
        aria-label={label}
        onCheckedChange={onChange}
        className={joinClasses('switch-track', checked && 'switch-track--on')}
      >
        <SwitchPrimitive.Thumb className="switch-thumb" />
      </SwitchPrimitive.Root>
    </div>
  )
}
