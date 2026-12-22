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
import { cleanup, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, test, vi } from 'vitest'

import { STATUS_QUERY_KEY } from '@/lib/status-query'
import { Route } from '@/routes/_authenticated/chat/$chatId'

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
})

test('a web preset runs in an isolated frame and can open separately without an opener', async () => {
  const url = 'https://chat.example/app'
  const client = new QueryClient()
  client.setQueryData(STATUS_QUERY_KEY, { Chats: [{ Example: url }] })
  vi.spyOn(Route, 'useParams').mockReturnValue({ chatId: '0' })
  const open = vi.spyOn(window, 'open').mockReturnValue(null)
  const Chat = Route.options.component
  if (!Chat) throw new Error('Missing chat route component')
  render(
    <QueryClientProvider client={client}>
      <Chat />
    </QueryClientProvider>
  )

  const frame = screen.getByTitle('Chat preset: Example')
  expect(frame).toHaveAttribute('src', url)
  expect(frame).toHaveAttribute(
    'sandbox',
    'allow-scripts allow-forms allow-popups'
  )
  expect(frame).toHaveAttribute('referrerpolicy', 'no-referrer')
  expect(frame).not.toHaveAttribute('allow')
  expect(open).not.toHaveBeenCalled()
  await userEvent.click(screen.getByRole('button', { name: 'Open in new tab' }))
  expect(open).toHaveBeenCalledWith(url, '_blank', 'noopener,noreferrer')
})
