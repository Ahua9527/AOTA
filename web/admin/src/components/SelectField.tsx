import * as SelectPrimitive from '@radix-ui/react-select'
import { Icon } from './Icon'
import { joinClasses } from '../lib/format'

const EMPTY_SENTINEL = '__aota_empty__'

export interface SelectOption {
  value: string
  label: string
}

/**
 * Accessible Select dropdown powered by Radix Select (replaces native OS <select>).
 */
export function SelectField({
  value, onChange, options, placeholder, ariaLabel, disabled, compact = false, className,
}: {
  value: string
  onChange: (next: string) => void
  options: SelectOption[]
  placeholder?: string
  ariaLabel?: string
  disabled?: boolean
  compact?: boolean
  className?: string
}) {
  const encoded = value === '' ? EMPTY_SENTINEL : value
  return (
    <SelectPrimitive.Root
      value={encoded}
      disabled={disabled}
      onValueChange={(next) => onChange(next === EMPTY_SENTINEL ? '' : next)}
    >
      <SelectPrimitive.Trigger
        aria-label={ariaLabel}
        className={joinClasses('radix-select-trigger', compact && 'radix-select-trigger--compact', className)}
      >
        <SelectPrimitive.Value placeholder={placeholder} />
        <SelectPrimitive.Icon className="radix-select-icon">
          <Icon name="chevron-down" size={14} />
        </SelectPrimitive.Icon>
      </SelectPrimitive.Trigger>
      <SelectPrimitive.Portal>
        <SelectPrimitive.Content className="radix-select-content" position="popper" sideOffset={6} align="start">
          <SelectPrimitive.Viewport className="radix-select-viewport">
            {options.map((opt) => {
              const itemVal = opt.value === '' ? EMPTY_SENTINEL : opt.value
              return (
                <SelectPrimitive.Item key={itemVal} value={itemVal} className="radix-select-item">
                  <SelectPrimitive.ItemText>{opt.label}</SelectPrimitive.ItemText>
                  <SelectPrimitive.ItemIndicator className="radix-select-check">
                    <Icon name="check" size={14} />
                  </SelectPrimitive.ItemIndicator>
                </SelectPrimitive.Item>
              )
            })}
          </SelectPrimitive.Viewport>
        </SelectPrimitive.Content>
      </SelectPrimitive.Portal>
    </SelectPrimitive.Root>
  )
}
