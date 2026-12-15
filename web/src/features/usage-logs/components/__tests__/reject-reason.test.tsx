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
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, test, vi } from 'vitest'

import { api } from '@/lib/api'

import type { UsageLog } from '../../data/schema'
import type { LogOtherData } from '../../types'
import { DetailsDialog } from '../dialogs/details-dialog'
import { RequestEvidence } from '../request-evidence'

const queryClients: QueryClient[] = []

function makeLog(other: LogOtherData): UsageLog {
  return {
    id: 1,
    user_id: 1,
    created_at: 1,
    type: 5,
    content: 'request rejected',
    username: 'user',
    token_name: 'token',
    model_name: 'gpt-test',
    quota: 0,
    prompt_tokens: 0,
    completion_tokens: 0,
    use_time: 0,
    is_stream: false,
    channel: 1,
    channel_name: 'channel',
    token_id: 1,
    group: 'default',
    ip: '',
    other: JSON.stringify(other),
    request_id: 'req-1',
    upstream_request_id: '',
  }
}

function renderDetails(isAdmin: boolean): void {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  const freshAt = Date.now() + 60_000
  queryClient.setQueryData(['status'], {}, { updatedAt: freshAt })
  queryClients.push(queryClient)

  render(
    <QueryClientProvider client={queryClient}>
      <DetailsDialog
        log={makeLog({
          admin_info: {
            reject_reason: 'blocked by channel policy',
            claude_diagnostics: { stop_details: { category: 'cyber' } },
            claude_refusal_waived_quota: 42,
          },
        })}
        isAdmin={isAdmin}
        isRoot={false}
        open
        onOpenChange={() => undefined}
      />
    </QueryClientProvider>
  )
}

afterEach(() => {
  for (const queryClient of queryClients) {
    queryClient.clear()
  }
  queryClients.length = 0
})

describe('usage log reject reason', () => {
  test('shows the nested admin reject reason to admins', () => {
    renderDetails(true)

    expect(screen.getByText('cyber')).toBeInTheDocument()
    expect(screen.getByText('Fee waived')).toBeInTheDocument()
    expect(screen.getByText('Reject Reason')).toBeInTheDocument()
    expect(screen.getByText('blocked by channel policy')).toBeInTheDocument()
  })

  test('hides the nested admin reject reason from non-admin users', () => {
    renderDetails(false)

    expect(screen.queryByText('cyber')).toBeNull()
    expect(screen.queryByText('Fee waived')).toBeNull()
    expect(screen.queryByText('Reject Reason')).toBeNull()
    expect(screen.queryByText('blocked by channel policy')).toBeNull()
  })
})

test('alerts open a filtered list and fetch audited details only on expansion', async () => {
  const user = userEvent.setup()
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  queryClients.push(client)
  const item = {
    id: 7,
    user_id: 3,
    token_id: 12,
    channel_id: 4,
    request_id: 'trace-77',
    created_at: 1,
    model: 'test-model',
    route: '/v1/messages',
    status: 200,
    result: 'review',
    interruption: 'charged_interruption',
    input: 42,
    output: 0,
  }
  const get = vi.spyOn(api, 'get').mockImplementation(async (url, config) => {
    if (url.endsWith('/7')) {
      return {
        data: {
          success: true,
          data: {
            category: 'cyber',
            reason: 'flush_failed',
            delivery: {
              gateway: 'flush_failed',
              upstream_stop: true,
              disconnected: false,
              first_frame_ms: 0,
              max_gap_ms: 451,
              last_frame_ms: 500,
            },
            waived: false,
            attempts: [
              { sequence: 1, channel: 4, id: 'proxy-77', status: 200 },
            ],
          },
        },
      }
    }
    const empty =
      (config?.params as { result?: string } | undefined)?.result === 'zero'
    return { data: { success: true, enabled: true, data: empty ? [] : [item] } }
  })
  try {
    render(
      <QueryClientProvider client={client}>
        <RequestEvidence />
      </QueryClientProvider>
    )
    await user.click(
      await screen.findByRole('button', { name: /Request evidence/ })
    )
    await user.click(
      await screen.findByRole('button', { name: 'Charged interruption' })
    )
    const expand = await screen.findByRole('button', { name: 'View evidence' })
    expect(screen.getAllByText('Priority review')).toHaveLength(2)
    expect(screen.getAllByText('Charged interruption')).toHaveLength(2)
    expect(expand).toHaveAttribute('aria-expanded', 'false')
    expect(screen.queryByText('proxy-77')).toBeNull()
    expect(screen.getByRole('button', { name: 'Previous' })).toBeDisabled()
    expect(screen.getByRole('button', { name: 'Next' })).toBeDisabled()
    await user.type(screen.getByRole('textbox'), '#0')
    await user.click(screen.getByRole('button', { name: 'Search' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('Invalid ID')
    await user.click(expand)
    expect(await screen.findByText('proxy-77')).toBeInTheDocument()
    expect(screen.getByText('cyber')).toBeInTheDocument()
    expect(screen.getByText('Flush failed')).toBeInTheDocument()
    expect(screen.getByText('0 ms')).toBeInTheDocument()
    expect(screen.getByText('451 ms')).toBeInTheDocument()
    expect(
      get.mock.calls.some(
        ([, options]) =>
          (options?.params as { result?: string } | undefined)?.result ===
          'charged_interruption'
      )
    ).toBe(true)
    await user.click(screen.getByRole('button', { name: 'Zero output' }))
    expect(await screen.findByText('No results')).toBeInTheDocument()
    expect(screen.queryByText('proxy-77')).toBeNull()
  } finally {
    get.mockRestore()
  }
})

test('evidence alerts show unavailable on server-reported errors', async () => {
  const client = new QueryClient()
  queryClients.push(client)
  const get = vi
    .spyOn(api, 'get')
    .mockResolvedValue({ data: { success: false, message: 'Unavailable' } })
  try {
    render(
      <QueryClientProvider client={client}>
        <RequestEvidence />
      </QueryClientProvider>
    )
    expect(await screen.findByRole('alert')).toHaveTextContent('Unavailable')
  } finally {
    get.mockRestore()
  }
})
