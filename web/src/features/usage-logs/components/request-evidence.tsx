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
import { zodResolver } from '@hookform/resolvers/zod'
import { useQuery } from '@tanstack/react-query'
import { useState } from 'react'
import { useForm } from 'react-hook-form'
import { useTranslation } from 'react-i18next'
import { z } from 'zod'

import { Dialog } from '@/components/dialog'
import { EmptyState } from '@/components/empty-state'
import { ErrorState } from '@/components/error-state'
import { LoadingState } from '@/components/loading-state'
import { StatusBadge } from '@/components/status-badge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { toIntlLocale } from '@/i18n/languages'
import { api } from '@/lib/api'
import {
  formatLogQuota,
  formatNumber,
  formatTimestampToDate,
} from '@/lib/format'
import { requireServerSuccess } from '@/lib/server-error-message'
import { useAuthStore } from '@/stores/auth-store'

import { DetailRow, DetailSection } from './dialogs/log-detail-layout'

const evidenceFilter = z.object({
  query: z
    .string()
    .trim()
    .max(64)
    .refine(
      (value) =>
        !value.startsWith('#') ||
        (/^#[1-9]\d*$/.test(value) &&
          Number.isSafeInteger(Number(value.slice(1))))
    ),
})
const results = [
  'refusal',
  'review',
  'zero',
  'charged_interruption',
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
  interruption?: 'interrupted' | 'charged_interruption'
  input: number | null
  output: number | null
}
type Delivery = {
  upstream_stop: boolean
  upstream_error?: boolean
  protocol_error?: string
  disconnected: boolean
  gateway:
    | 'flushed'
    | 'write_failed'
    | 'flush_failed'
    | 'cancelled'
    | 'incomplete'
  first_frame_ms?: number
  first_text_ms?: number
  last_frame_ms?: number
  max_gap_ms: number
  display?: string
}
type Detail = {
  delivery?: Delivery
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
  quota?: number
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
    charged_interruption: t('Charged interruption'),
    interrupted: t('Interrupted'),
    failure: t('Failed'),
    normal: t('Normal'),
    alerts: t('All alerts'),
  }
}

export function EvidenceBadge(props: { result: Result }) {
  const labels = useLabels()
  const danger =
    props.result === 'refusal' ||
    props.result === 'review' ||
    props.result === 'charged_interruption'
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

function DeliveryFields(props: { delivery: Delivery }) {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const d = props.delivery
  const states = {
    flushed: t('Flushed by gateway'),
    write_failed: t('Write failed'),
    flush_failed: t('Flush failed'),
    cancelled: t('Cancelled'),
    incomplete: d.upstream_error ? t('Upstream error') : t('Interrupted'),
  }
  const protocolErrors: Record<string, string> = {
    missing_message_start: t('Missing message start'),
    missing_terminal_delta: t('Missing final message delta'),
    missing_final_usage: t('Missing final usage'),
  }
  const ms = (n?: number) => (n == null ? '—' : `${formatNumber(n, locale)} ms`)
  return (
    <>
      <DetailRow
        label={t('Upstream stop event')}
        value={d.upstream_stop ? t('Yes') : t('No')}
      />
      <DetailRow
        label={t('Gateway')}
        value={states[d.gateway] ?? t('Unknown')}
      />
      <DetailRow
        label={t('Disconnect detected')}
        value={d.disconnected ? t('Yes') : t('No')}
      />
      {d.protocol_error && (
        <DetailRow
          label={t('Upstream error')}
          value={protocolErrors[d.protocol_error] ?? t('Unknown')}
        />
      )}
      {d.display && (
        <DetailRow label={t('Thinking display')} value={d.display} />
      )}
      <DetailRow label={t('First frame')} value={ms(d.first_frame_ms)} />
      <DetailRow label={t('First text')} value={ms(d.first_text_ms)} />
      <DetailRow label={t('Longest frame gap')} value={ms(d.max_gap_ms)} />
      <DetailRow label={t('Last frame')} value={ms(d.last_frame_ms)} />
    </>
  )
}

function EvidenceFields(props: { entry: Entry }) {
  const { t } = useTranslation()
  const viewer = useAuthStore((state) => state.auth.user?.id)
  const { data, isError } = useQuery({
    queryKey: ['request-evidence-detail', viewer, props.entry.id],
    gcTime: 0,
    retry: false,
    refetchOnWindowFocus: false,
    queryFn: async () =>
      requireServerSuccess(
        (
          await api.get<{ success: boolean; data: Detail }>(
            `/api/log/evidence/${props.entry.id}`
          )
        ).data
      ).data,
  })
  if (isError) {
    return <ErrorState title={t('Failed to load data')} className='min-h-0' />
  }
  if (!data) return <LoadingState size='sm' inline message={t('Loading...')} />
  return (
    <DetailSection label={t('Request evidence')}>
      <DetailRow label={t('Request ID')} value={props.entry.request_id} mono />
      <DetailRow label={t('Channel')} value={props.entry.channel_id} />
      <DetailRow
        label={t('Reason')}
        value={data.reason || data.end || t('Unknown')}
      />
      {data.delivery && <DeliveryFields delivery={data.delivery} />}
      <DetailRow label={t('Category')} value={data.category || t('Unknown')} />
      {data.quota != null && (
        <DetailRow label={t('Cost')} value={formatLogQuota(data.quota)} />
      )}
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
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const [open, setOpen] = useState(false)
  const e = props.entry
  return (
    <div className='flex flex-col gap-2 border-b py-3'>
      <div className='flex flex-wrap items-center justify-between gap-2 text-xs'>
        <EvidenceBadge result={e.result} />
        {e.interruption && <EvidenceBadge result={e.interruption} />}
        <span>{formatTimestampToDate(e.created_at)}</span>
        <span>
          {t('User')} #{e.user_id} · {t('Key')} #{e.token_id}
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
        {e.model} · {e.route} · HTTP {e.status} ·{' '}
        {formatNumber(e.input, locale)} / {formatNumber(e.output, locale)}
      </p>
      {open && <EvidenceFields entry={e} />}
    </div>
  )
}

export function RequestEvidence() {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const labels = useLabels()
  const [open, setOpen] = useState(false)
  const [result, setResult] = useState<Result | 'alerts'>('alerts')
  const viewer = useAuthStore((state) => state.auth.user?.id)
  const {
    register,
    handleSubmit,
    formState: { errors },
  } = useForm({
    defaultValues: { query: '' },
    resolver: zodResolver(evidenceFilter),
  })
  const [filter, setFilter] = useState('')
  const [pages, setPages] = useState<number[]>([])
  const before = pages.at(-1)
  const alerts = useQuery({
    queryKey: ['request-evidence-alerts', viewer],
    retry: false,
    gcTime: 0,
    refetchInterval: 30000,
    queryFn: async () =>
      requireServerSuccess(
        (
          await api.get<{ success: boolean; data: Entry[]; enabled: boolean }>(
            '/api/log/evidence/',
            { params: { result: 'alerts' } }
          )
        ).data
      ),
  })
  const page = useQuery({
    queryKey: ['request-evidence', viewer, result, before, filter],
    enabled: open && !alerts.isError,
    refetchInterval: before ? false : 30000,
    retry: false,
    gcTime: 0,
    queryFn: async () =>
      requireServerSuccess(
        (
          await api.get<{ success: boolean; data: Entry[] }>(
            '/api/log/evidence/',
            {
              params: {
                result,
                before,
                ...(/^#\d+$/.test(filter)
                  ? { token_id: filter.slice(1) }
                  : { request_id: filter }),
              },
            }
          )
        ).data
      ).data,
  })
  if (alerts.isError) return <span role='alert'>{t('Unavailable')}</span>
  if (alerts.data?.enabled === false) return null
  const entries = page.isError ? [] : (page.data ?? [])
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
            label={`${labels.alerts} ${count > 50 ? '50+' : formatNumber(count, locale)}`}
          />
        )}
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
          onSubmit={handleSubmit(({ query }) => {
            setFilter(query)
            setPages([])
            if (filter === query && !before) void page.refetch()
          })}
        >
          <Input
            aria-label={t('Request ID or #Key ID')}
            placeholder={t('Request ID or #Key ID')}
            aria-invalid={!!errors.query}
            aria-describedby={errors.query ? 'evidence-query-error' : undefined}
            {...register('query')}
          />
          <Button type='submit' variant='outline'>
            {t('Search')}
          </Button>
        </form>
        {errors.query && (
          <p
            role='alert'
            id='evidence-query-error'
            className='text-destructive text-sm'
          >
            {t('Invalid ID')}
          </p>
        )}
        {page.isLoading && <LoadingState size='sm' />}
        {page.isError && (
          <ErrorState
            title={t('Failed to load data')}
            onRetry={() => void page.refetch()}
          />
        )}
        {page.isSuccess && entries.length === 0 && (
          <EmptyState title={t('No results')} />
        )}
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
