/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { useId } from 'react'
import { useTranslation } from 'react-i18next'

import { Label } from '@/components/ui/label'
import { NativeSelect, NativeSelectOption } from '@/components/ui/native-select'

import type { ModelMappingPolicy } from '../lib/model-mapping-validation'

type ModelMappingAccountingProps = {
  clientModel: string
  upstreamModel: string | null
  policy?: ModelMappingPolicy
  onChange: (policy: ModelMappingPolicy) => void
  disabled?: boolean
}

export function ModelMappingAccounting(props: ModelMappingAccountingProps) {
  const { t } = useTranslation()
  const id = useId()
  const billingSource = props.policy?.billing_source || 'request'
  const statisticsSource = props.policy?.statistics_source || 'request'
  const valid = Boolean(props.clientModel && props.upstreamModel)
  const billingModel =
    billingSource === 'upstream' ? props.upstreamModel : props.clientModel
  const statisticsModel =
    statisticsSource === 'upstream' ? props.upstreamModel : props.clientModel

  return (
    <div className='space-y-3 border-t pt-3'>
      <div className='grid grid-cols-1 gap-3 sm:grid-cols-2'>
        <div className='min-w-0 space-y-2'>
          <Label htmlFor={`${id}-billing`}>
            {t('Pricing configuration source')}
          </Label>
          <NativeSelect
            id={`${id}-billing`}
            className='w-full'
            value={billingSource}
            disabled={props.disabled || !valid}
            aria-describedby={`${id}-billing-help`}
            onChange={(event) =>
              props.onChange({
                ...props.policy,
                billing_source:
                  event.target.value === 'upstream' ? 'upstream' : 'request',
              })
            }
          >
            <NativeSelectOption value='request'>
              {t('Client model: {{model}} (default)', {
                model: props.clientModel || '—',
              })}
            </NativeSelectOption>
            <NativeSelectOption value='upstream'>
              {t('Upstream model: {{model}}', {
                model: props.upstreamModel || '—',
              })}
            </NativeSelectOption>
          </NativeSelect>
          <p
            id={`${id}-billing-help`}
            className='text-muted-foreground text-xs'
          >
            {t(
              'Selects the model whose prices, ratios and billing expression are used.'
            )}
          </p>
        </div>
        <div className='min-w-0 space-y-2'>
          <Label htmlFor={`${id}-statistics`}>
            {t('Usage statistics attribution')}
          </Label>
          <NativeSelect
            id={`${id}-statistics`}
            className='w-full'
            value={statisticsSource}
            disabled={props.disabled || !valid}
            aria-describedby={`${id}-statistics-help`}
            onChange={(event) =>
              props.onChange({
                ...props.policy,
                statistics_source:
                  event.target.value === 'upstream' ? 'upstream' : 'request',
              })
            }
          >
            <NativeSelectOption value='request'>
              {t('Client model: {{model}} (default)', {
                model: props.clientModel || '—',
              })}
            </NativeSelectOption>
            <NativeSelectOption value='upstream'>
              {t('Upstream model: {{model}}', {
                model: props.upstreamModel || '—',
              })}
            </NativeSelectOption>
          </NativeSelect>
          <p
            id={`${id}-statistics-help`}
            className='text-muted-foreground text-xs'
          >
            {t(
              'Groups requests, tokens and costs in reports without changing the charge.'
            )}
          </p>
        </div>
      </div>
      <div
        className='bg-muted/40 rounded-md p-3 text-sm'
        role='status'
        aria-live='polite'
      >
        {valid ? (
          <>
            <p className='mb-1 font-medium'>{t('Effective configuration')}</p>
            <p className='break-all'>
              {props.clientModel} → {props.upstreamModel}
            </p>
            <p className='mt-1 break-words'>
              {t(
                'Bill using {{billingModel}}; attribute usage to {{statisticsModel}}.',
                {
                  billingModel,
                  statisticsModel,
                }
              )}
            </p>
          </>
        ) : (
          <p>
            {t(
              'Enter a valid, non-circular model mapping to configure accounting.'
            )}
          </p>
        )}
      </div>
    </div>
  )
}
