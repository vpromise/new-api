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
import { useQuery } from '@tanstack/react-query'
import { useState } from 'react'
import { useTranslation } from 'react-i18next'

import { Dialog } from '@/components/dialog'
import { StatusBadge } from '@/components/status-badge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { api } from '@/lib/api'
import { formatTimestampToDate } from '@/lib/format'

import { DetailRow, DetailSection } from './dialogs/log-detail-layout'

const results = [
  'refusal',
  'review',
  'zero',
  'interrupted',
  'failure',
  'normal',
] as const
type Result = (typeof results)[number]
type Entry = {
  id: number
  created_at: number
  request_id: string
  user_id: number
  token_id: number
  channel_id: number
  route: string
  model: string
  status: number
  result: Result
  input: number | null
  output: number | null
}
type Detail = {
  category?: string
  reason?: string
  end?: string
  attempts?: {
    sequence: number
    channel: number
    id?: string
    status: number
  }[]
  body_mac?: string
  bytes: number
  waived: boolean
  estimated: boolean
  prewarm: boolean
}

function useLabels() {
  const { t } = useTranslation()
  return {
    refusal: t('Upstream refusal'),
    review: t('Priority review'),
    zero: t('Zero output'),
    interrupted: t('Interrupted'),
    failure: t('Failed'),
    normal: t('Normal'),
    alerts: t('All alerts'),
  }
}

export function EvidenceBadge(props: { result: Result }) {
  const labels = useLabels()
  const danger = props.result === 'refusal' || props.result === 'review'
  let variant: 'danger' | 'success' | 'warning' | 'orange' = 'warning'
  if (danger) variant = 'danger'
  if (props.result === 'normal') variant = 'success'
  if (props.result === 'zero') variant = 'orange'
  return (
    <StatusBadge
      size='sm'
      variant={variant}
      label={labels[props.result]}
      copyable={false}
    />
  )
}

function EvidenceFields(props: { entry: Entry }) {
  const { t } = useTranslation()
  const { data, isError } = useQuery({
    queryKey: ['request-evidence-detail', props.entry.id],
    gcTime: 0,
    retry: false,
    refetchOnWindowFocus: false,
    queryFn: async () =>
      (await api.get<{ data: Detail }>(`/api/log/evidence/${props.entry.id}`))
        .data.data,
  })
  if (isError) return <p role='alert'>{t('Failed to load data')}</p>
  if (!data) return <p role='status'>{t('Loading...')}</p>
  return (
    <DetailSection label={t('Request evidence')}>
      <DetailRow label={t('Request ID')} value={props.entry.request_id} mono />
      <DetailRow label={t('Channel')} value={props.entry.channel_id} />
      <DetailRow
        label={t('Reason')}
        value={data.reason || data.end || t('Unknown')}
      />
      <DetailRow label={t('Category')} value={data.category || t('Unknown')} />
      <DetailRow
        label={t('Fee waived')}
        value={data.waived ? t('Yes') : t('No')}
      />
      {data.estimated && <DetailRow label={t('Estimated')} value={t('Yes')} />}
      {data.prewarm && (
        <DetailRow label={t('Cache warm-up')} value={t('Yes')} />
      )}
      {data.attempts?.map((a) => (
        <DetailRow
          key={a.sequence}
          label={`#${a.channel} · HTTP ${a.status || '—'}`}
          value={a.id || '—'}
          mono
        />
      ))}
      <DetailRow
        label={t('Request fingerprint')}
        value={data.body_mac || '—'}
        mono
      />
    </DetailSection>
  )
}

function EvidenceItem(props: { entry: Entry }) {
  const { t } = useTranslation()
  const [open, setOpen] = useState(false)
  const e = props.entry
  return (
    <div className='space-y-2 border-b py-3'>
      <div className='flex flex-wrap items-center justify-between gap-2 text-xs'>
        <EvidenceBadge result={e.result} />
        <span>{formatTimestampToDate(e.created_at)}</span>
        <span>
          {t('User')} #{e.user_id} · Key #{e.token_id}
        </span>
        <Button
          size='sm'
          variant='outline'
          aria-expanded={open}
          onClick={() => setOpen(!open)}
        >
          {open ? t('Close') : t('View evidence')}
        </Button>
      </div>
      <p className='text-muted-foreground font-mono text-xs break-all'>
        {e.model} · {e.route} · HTTP {e.status} · {e.input ?? '—'} /{' '}
        {e.output ?? '—'}
      </p>
      {open && <EvidenceFields entry={e} />}
    </div>
  )
}

export function RequestEvidence() {
  const { t } = useTranslation()
  const labels = useLabels()
  const [open, setOpen] = useState(false)
  const [result, setResult] = useState<Result | 'alerts'>('alerts')
  const [query, setQuery] = useState('')
  const [filter, setFilter] = useState('')
  const [pages, setPages] = useState<number[]>([])
  const before = pages.at(-1)
  const alerts = useQuery({
    queryKey: ['request-evidence-alerts'],
    retry: false,
    gcTime: 0,
    refetchInterval: 30000,
    queryFn: async () =>
      (
        await api.get<{ data: Entry[]; enabled: boolean }>(
          '/api/log/evidence/',
          { params: { result: 'refusal' } }
        )
      ).data,
  })
  const page = useQuery({
    queryKey: ['request-evidence', result, before, filter],
    enabled: open,
    retry: false,
    gcTime: 0,
    queryFn: async () =>
      (
        await api.get<{ data: Entry[] }>('/api/log/evidence/', {
          params: {
            result,
            before,
            ...(/^#\d+$/.test(filter)
              ? { token_id: filter.slice(1) }
              : { request_id: filter }),
          },
        })
      ).data.data,
  })
  if (alerts.data?.enabled === false) return null
  const entries = page.data ?? []
  const count = alerts.data?.data.length ?? 0
  return (
    <>
      <Button size='sm' variant='outline' onClick={() => setOpen(true)}>
        {t('Request evidence')}
        {count > 0 && (
          <StatusBadge
            variant='danger'
            size='sm'
            copyable={false}
            label={`${labels.refusal} ${count > 50 ? '50+' : count}`}
          />
        )}
        {alerts.isError && <span role='alert'>{t('Unavailable')}</span>}
      </Button>
      <Dialog
        open={open}
        onOpenChange={setOpen}
        title={t('Request evidence')}
        description={t('Last 15 days. Detail access is audited.')}
        contentClassName='sm:max-w-3xl'
      >
        <div className='flex flex-wrap gap-1'>
          {(['alerts', ...results] as const).map((r) => (
            <Button
              key={r}
              variant={result === r ? 'default' : 'outline'}
              size='sm'
              aria-pressed={result === r}
              onClick={() => {
                setResult(r)
                setPages([])
              }}
            >
              {labels[r]}
            </Button>
          ))}
        </div>
        <form
          className='my-3 flex gap-2'
          onSubmit={(event) => {
            event.preventDefault()
            setFilter(query.trim())
            setPages([])
            if (filter === query.trim() && !before) void page.refetch()
          }}
        >
          <Input
            aria-label={t('Request ID or #Key ID')}
            placeholder={t('Request ID or #Key ID')}
            value={query}
            onChange={(event) => setQuery(event.target.value)}
          />
          <Button type='submit' variant='outline'>
            {t('Search')}
          </Button>
        </form>
        {page.isLoading && <p role='status'>{t('Loading...')}</p>}
        {page.isError && <p role='alert'>{t('Failed to load data')}</p>}
        {page.isSuccess && entries.length === 0 && <p>{t('No results')}</p>}
        {entries.slice(0, 50).map((entry) => (
          <EvidenceItem key={entry.id} entry={entry} />
        ))}
        <div className='mt-3 flex justify-end gap-2'>
          <Button
            variant='outline'
            size='sm'
            disabled={!before}
            onClick={() => setPages(pages.slice(0, -1))}
          >
            {t('Previous')}
          </Button>
          <Button
            variant='outline'
            size='sm'
            disabled={entries.length <= 50}
            onClick={() => setPages([...pages, entries[49].id])}
          >
            {t('Next')}
          </Button>
        </div>
      </Dialog>
    </>
  )
}
