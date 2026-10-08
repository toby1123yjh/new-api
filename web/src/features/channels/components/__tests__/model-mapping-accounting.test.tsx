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
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useState } from 'react'
import { describe, expect, test } from 'vitest'

import {
  CHANNEL_FORM_DEFAULT_VALUES,
  transformChannelToFormDefaults,
  transformFormDataToCreatePayload,
} from '../../lib/channel-form'
import {
  resolveMappingTarget,
  type ModelMappingPolicy,
} from '../../lib/model-mapping-validation'
import { channelSchema } from '../../types'
import { ModelMappingAccounting } from '../model-mapping-accounting'
import { ModelMappingEditor } from '../model-mapping-editor'

function AccountingForm() {
  const [policy, setPolicy] = useState<ModelMappingPolicy>({})
  return (
    <ModelMappingAccounting
      clientModel='my-gpt'
      upstreamModel='gpt-4o'
      policy={policy}
      onChange={setPolicy}
    />
  )
}

function MappingForm() {
  const [mapping, setMapping] = useState('{"my-gpt":"gpt-4o"}')
  const [policies, setPolicies] = useState<Record<string, ModelMappingPolicy>>({
    'my-gpt': { billing_source: 'upstream', statistics_source: 'request' },
  })
  return (
    <ModelMappingEditor
      value={mapping}
      onChange={setMapping}
      policies={policies}
      onPoliciesChange={setPolicies}
    />
  )
}

describe('model mapping accounting', () => {
  test('changing pricing and statistics updates only the selected source and previews both names', async () => {
    const user = userEvent.setup()
    render(<AccountingForm />)
    const pricing = screen.getByRole('combobox', {
      name: 'Pricing configuration source',
    })
    const statistics = screen.getByRole('combobox', {
      name: 'Usage statistics attribution',
    })
    expect(screen.getByRole('status')).toHaveTextContent(
      'Bill using my-gpt; attribute usage to my-gpt.'
    )
    await user.selectOptions(pricing, 'upstream')
    await user.tab()
    expect(statistics).toHaveFocus()
    expect(statistics).toHaveValue('request')
    expect(screen.getByRole('status')).toHaveTextContent(
      'Bill using gpt-4o; attribute usage to my-gpt.'
    )
    await user.selectOptions(statistics, 'upstream')
    expect(pricing).toHaveValue('upstream')
    expect(screen.getByRole('status')).toHaveTextContent(
      'Bill using gpt-4o; attribute usage to gpt-4o.'
    )
    await user.selectOptions(pricing, 'request')
    expect(screen.getByRole('status')).toHaveTextContent(
      'Bill using my-gpt; attribute usage to gpt-4o.'
    )
  })

  test('renaming a visual mapping preserves its accounting choices across JSON mode', async () => {
    const user = userEvent.setup()
    render(<MappingForm />)
    const alias = await screen.findByLabelText('Request Model Name')
    await user.click(alias)
    await user.keyboard('{Control>}a{/Control}new-alias')
    expect(
      screen.getByRole('combobox', { name: 'Pricing configuration source' })
    ).toHaveValue('upstream')
    expect(screen.getByRole('status')).toHaveTextContent(
      'attribute usage to new-alias'
    )
    await user.click(screen.getByRole('tab', { name: 'JSON' }))
    await user.click(screen.getByRole('tab', { name: 'Visual' }))
    await waitFor(() =>
      expect(
        screen.getByRole('combobox', { name: 'Pricing configuration source' })
      ).toHaveValue('upstream')
    )
    await user.click(screen.getByRole('button', { name: 'Delete mapping' }))
    expect(
      screen.queryByRole('combobox', { name: 'Pricing configuration source' })
    ).not.toBeInTheDocument()
  })

  test.each([
    {
      name: 'an incomplete mapping',
      clientModel: '',
      upstreamModel: '',
      disabled: false,
    },
    {
      name: 'a circular mapping',
      clientModel: 'alias',
      upstreamModel: null,
      disabled: false,
    },
    {
      name: 'read-only settings',
      clientModel: 'alias',
      upstreamModel: 'target',
      disabled: true,
    },
  ])('$name disables both accounting selectors', (value) => {
    render(
      <ModelMappingAccounting
        {...value}
        onChange={() => {
          throw new Error('disabled setting changed')
        }}
      />
    )
    for (const select of screen.getAllByRole('combobox')) {
      expect(select).toBeDisabled()
    }
  })

  test('clearing an alias while renaming keeps the row and its accounting choices', async () => {
    const user = userEvent.setup()
    render(<MappingForm />)
    const alias = await screen.findByLabelText('Request Model Name')
    await user.clear(alias)
    expect(screen.getByLabelText('Request Model Name')).toHaveFocus()
    expect(
      screen.getByRole('combobox', { name: 'Pricing configuration source' })
    ).toBeDisabled()
    await user.type(alias, 'replacement')
    expect(
      screen.getByRole('combobox', { name: 'Pricing configuration source' })
    ).toHaveValue('upstream')
    expect(screen.getByRole('status')).toHaveTextContent(
      'attribute usage to replacement'
    )
  })

  test('long model names remain complete in the effective configuration preview', () => {
    const clientModel =
      'my-company-production-gpt-with-a-very-long-public-model-alias'
    const upstreamModel =
      'gpt-4o-2024-11-20-with-a-very-long-upstream-model-identifier-for-production'
    render(
      <ModelMappingAccounting
        clientModel={clientModel}
        upstreamModel={upstreamModel}
        policy={{ billing_source: 'upstream' }}
        onChange={() => {}}
      />
    )
    expect(screen.getByRole('status')).toHaveTextContent(
      `Bill using ${upstreamModel}; attribute usage to ${clientModel}.`
    )
  })

  test('chained mappings preview the final upstream model and reject a cycle', () => {
    expect(
      resolveMappingTarget(
        { alias: 'hop', hop: 'target', target: 'target' },
        'alias'
      )
    ).toBe('target')
    expect(
      resolveMappingTarget({ alias: 'hop', hop: 'alias' }, 'alias')
    ).toBeNull()
  })

  test('saving and reopening keeps independent choices and unrelated channel settings', () => {
    const policies: Record<string, ModelMappingPolicy> = {
      alias: { billing_source: 'upstream', statistics_source: '' },
      deleted: { billing_source: 'upstream' },
    }
    const form = {
      ...CHANNEL_FORM_DEFAULT_VALUES,
      name: 'mapping',
      models: 'alias',
      model_mapping: '{"alias":"target"}',
      model_mapping_policies: policies,
      settings: '{"tool_loss_policy":"safe"}',
    }
    const payload = transformFormDataToCreatePayload(form).channel
    expect(JSON.parse(payload.settings || '{}')).toMatchObject({
      tool_loss_policy: 'safe',
      model_mapping_policies: { alias: policies.alias },
    })
    expect(
      JSON.parse(payload.settings || '{}').model_mapping_policies
    ).not.toHaveProperty('deleted')
    const channel = channelSchema.parse({
      ...payload,
      id: 1,
      key: '',
      other: '',
      remark: '',
      created_time: 0,
      test_time: 0,
      response_time: 0,
      balance_updated_time: 0,
      channel_info: {},
    })
    expect(
      transformChannelToFormDefaults(channel).model_mapping_policies
    ).toEqual({ alias: policies.alias })
    const restored = transformFormDataToCreatePayload({
      ...form,
      model_mapping: '  ',
      model_mapping_policies: {},
    }).channel
    expect(JSON.parse(restored.settings || '{}')).not.toHaveProperty(
      'model_mapping_policies'
    )
  })
})
