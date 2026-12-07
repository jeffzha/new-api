import { useQuery } from '@tanstack/react-query'
import { CreditCard, Info, Link2, Network, WalletCards } from 'lucide-react'
import { useTranslation } from 'react-i18next'

import { CopyButton } from '@/components/copy-button'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Progress } from '@/components/ui/progress'
import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from '@/components/ui/tooltip'
import { api } from '@/lib/api'
import { requireServerSuccess } from '@/lib/server-error-message'

export interface TopupTrace {
  topup_id: number
  user_id: number
  trade_no: string
  provider: string
  method: string
  paid_at: number
  payment_reference: string
  payment_transaction_id?: string
  payment_merchant_order?: string
  payment_merchant_id?: string
  wechat_transaction_id: string
  wechat_merchant_order: string
  wechat_merchant_id: string
  evidence_status: string
  paid_cents: number | null
  consumed_cents: number | null
  remaining_cents: number | null
  issued_cents: number
  reserved_cents: number
  uninvoiced_cents: number | null
  available_cents: number | null
  allocation_basis: string
  allocation_issue?: string
}

export function RechargeTrace(props: { trace: TopupTrace }) {
  const { t } = useTranslation()
  const trace = props.trace
  const isAlipay = trace.method === 'alipay'
  const isWechat = trace.method === 'wxpay'
  const transaction = isWechat
    ? trace.payment_transaction_id || trace.wechat_transaction_id
    : trace.payment_transaction_id
  const merchantOrder = isWechat
    ? trace.payment_merchant_order || trace.wechat_merchant_order
    : trace.payment_merchant_order
  const merchantID = isWechat
    ? trace.payment_merchant_id || trace.wechat_merchant_id
    : trace.payment_merchant_id
  const stages = [
    {
      title: t('Platform'),
      icon: WalletCards,
      tone: 'bg-info/10 text-info',
      fields: [{ label: t('Recharge order'), value: trace.trade_no }],
      relation:
        trace.provider === 'epay' ? t("Also Epay's merchant order") : '',
    },
  ]
  if (trace.provider === 'epay') {
    stages.push({
      title: 'Epay',
      icon: Network,
      tone: 'bg-primary/10 text-primary',
      fields: [
        { label: t('Epay order number'), value: trace.payment_reference },
      ],
      relation:
        (isWechat || isAlipay) &&
        trace.payment_reference &&
        merchantOrder === trace.payment_reference
          ? t('Also the payment platform merchant order')
          : '',
    })
  }
  if (isWechat || isAlipay) {
    const fields = [
      {
        label: isAlipay
          ? t('Alipay transaction number')
          : t('WeChat transaction number'),
        value: transaction || '',
      },
    ]
    if (
      merchantOrder &&
      (trace.provider !== 'epay' || merchantOrder !== trace.payment_reference)
    ) {
      fields.push({
        label: t('Payment platform merchant order'),
        value: merchantOrder,
      })
    }
    if (merchantID) {
      fields.push({
        label: t('Payment platform merchant number'),
        value: merchantID,
      })
    }
    stages.push({
      title: isAlipay ? t('Alipay') : t('WeChat Pay'),
      icon: CreditCard,
      tone: 'bg-success/10 text-success',
      fields,
      relation: '',
    })
  }
  const balances = [
    [t('Paid'), trace.paid_cents, 'text-foreground'],
    [t('Consumed amount'), trace.consumed_cents, 'text-foreground'],
    [t('Unconsumed balance'), trace.remaining_cents, 'text-primary'],
  ] as const
  const invoices = [
    [
      t('Invoiced amount'),
      trace.issued_cents,
      'text-success',
      t(
        'The amount already covered by issued invoices. It is no longer reserved.'
      ),
    ],
    [
      t('Consumed but uninvoiced'),
      trace.uninvoiced_cents,
      'text-foreground',
      t(
        'Consumed recharge funds not yet invoiced, including pending applications. Unspent funds are excluded.'
      ),
    ],
    [
      t('Pending invoice amount'),
      trace.reserved_cents,
      'text-warning',
      t(
        'An application temporarily reserves invoice eligibility, not wallet funds. For example, with 30 yuan uninvoiced and 5 yuan pending, 25 yuan remains available to apply. Issuing, rejecting or cancelling clears that reservation. Zero means none is currently reserved.'
      ),
    ],
  ] as const
  const consumedProgress =
    trace.paid_cents != null &&
    trace.paid_cents > 0 &&
    trace.consumed_cents != null
      ? Math.min(
          100,
          Math.max(0, (trace.consumed_cents / trace.paid_cents) * 100)
        )
      : null
  const missingOrder = stages.some((stage) =>
    stage.fields.some((field) => !field.value)
  )
  return (
    <section className='min-w-0 space-y-5' aria-label={t('Payment flow')}>
      <div className='flex flex-wrap items-center justify-between gap-2'>
        <h4 className='text-sm font-medium'>{t('Payment flow')}</h4>
        {trace.paid_at > 0 && (
          <time
            dateTime={new Date(trace.paid_at * 1000).toISOString()}
            className='text-muted-foreground text-xs'
          >
            {new Date(trace.paid_at * 1000).toLocaleString()}
          </time>
        )}
      </div>
      <div className='space-y-3 border-y py-4'>
        <dl className='grid grid-cols-1 gap-4 min-[360px]:grid-cols-3'>
          {balances.map(([label, cents, tone]) => (
            <div key={label} className='min-w-0'>
              <dt className='text-muted-foreground text-xs leading-5'>
                {label}
              </dt>
              <dd
                className={`mt-1 text-lg font-semibold break-all tabular-nums sm:text-xl ${tone}`}
              >
                {cents == null
                  ? t('Not recorded')
                  : `¥${(cents / 100).toFixed(2)}`}
              </dd>
            </div>
          ))}
        </dl>
        {consumedProgress != null && (
          <Progress
            aria-label={t('Consumed amount')}
            value={consumedProgress}
          />
        )}
      </div>
      <ol
        aria-label={t('Linked payment orders')}
        className='grid grid-cols-1 gap-5 sm:grid-cols-3 sm:gap-6'
      >
        {stages.map((stage, index) => (
          <li
            key={stage.title}
            className={`relative min-w-0 pl-11 sm:pl-0 ${index < stages.length - 1 ? 'before:bg-border before:absolute before:top-9 before:bottom-[-1.25rem] before:left-4 before:w-px sm:before:top-4 sm:before:bottom-auto sm:before:left-10 sm:before:h-px sm:before:w-[calc(100%+0.5rem)]' : ''}`}
          >
            <div
              className={`absolute top-0 left-0 flex size-8 items-center justify-center rounded-full sm:relative ${stage.tone}`}
            >
              <stage.icon className='size-4' aria-hidden='true' />
            </div>
            <div className='min-w-0 space-y-2 sm:mt-3'>
              <p className='text-sm font-semibold'>{stage.title}</p>
              <dl className='space-y-3'>
                {stage.fields.map((field) => (
                  <div key={field.label} className='min-w-0'>
                    <dt className='text-muted-foreground text-xs'>
                      {field.label}
                    </dt>
                    <dd className='mt-1 flex min-w-0 items-start gap-1'>
                      <span className='min-w-0 flex-1 font-mono text-sm leading-6 break-all'>
                        {field.value || t('Not recorded')}
                      </span>
                      {field.value && (
                        <CopyButton
                          value={field.value}
                          className='size-8 sm:size-6'
                          iconClassName='size-3.5'
                          tooltip={t('Copy {{field}}', { field: field.label })}
                        />
                      )}
                    </dd>
                  </div>
                ))}
              </dl>
              {stage.relation && (
                <p className='text-muted-foreground flex items-start gap-1 text-xs leading-5'>
                  <Link2
                    className='mt-0.5 size-3.5 shrink-0'
                    aria-hidden='true'
                  />
                  {stage.relation}
                </p>
              )}
            </div>
          </li>
        ))}
      </ol>
      {(trace.evidence_status === 'mismatch' || missingOrder) && (
        <Alert
          variant={
            trace.evidence_status === 'mismatch' ? 'destructive' : 'default'
          }
        >
          <AlertDescription className='text-xs'>
            {trace.evidence_status === 'mismatch'
              ? t(
                  'Payment identifiers do not match; verify the original order before reconciliation.'
                )
              : t(
                  'Some payment identifiers are unavailable. Amounts are unchanged.'
                )}
          </AlertDescription>
        </Alert>
      )}
      <div className='space-y-3 border-t pt-4'>
        <h4 className='text-sm font-medium'>{t('Invoice allocation')}</h4>
        <dl className='grid grid-cols-1 gap-4 min-[360px]:grid-cols-3'>
          {invoices.map(([label, cents, tone, explanation]) => (
            <div key={label} className='min-w-0'>
              <dt className='text-muted-foreground text-xs leading-5'>
                <span className='inline-flex items-center gap-1'>
                  {label}
                  <Tooltip>
                    <TooltipTrigger
                      render={
                        <Button
                          type='button'
                          variant='ghost'
                          size='icon'
                          className='size-6 shrink-0'
                          aria-label={label}
                        />
                      }
                    >
                      <Info className='size-3.5' />
                    </TooltipTrigger>
                    <TooltipContent className='max-w-80 text-xs leading-5'>
                      {explanation}
                    </TooltipContent>
                  </Tooltip>
                </span>
              </dt>
              <dd
                className={`mt-1 text-sm font-medium break-all tabular-nums ${tone}`}
              >
                {cents == null
                  ? t('Not recorded')
                  : `¥${(cents / 100).toFixed(2)}`}
              </dd>
            </div>
          ))}
        </dl>
      </div>
      <p className='text-muted-foreground text-xs leading-5'>
        {trace.allocation_basis === 'legacy_reconstruction'
          ? t(
              'Legacy allocation is reconstructed; amounts reflect current balances.'
            )
          : t(
              'Amounts reflect current funding records; unconsumed balance includes pending holds.'
            )}
      </p>
    </section>
  )
}

export function LogRechargeTrace(props: {
  tradeNo?: string
  logId?: number
  enabled: boolean
}) {
  const { t } = useTranslation()
  const query = useQuery({
    queryKey: ['topup-trace', props.tradeNo, props.logId],
    enabled: props.enabled && Boolean(props.tradeNo || props.logId),
    queryFn: async () => {
      const response = await api.get<{
        success: boolean
        message?: string
        data: TopupTrace
      }>('/api/log/topup-trace', {
        params: props.tradeNo
          ? { trade_no: props.tradeNo }
          : { log_id: props.logId },
      })
      return requireServerSuccess(response.data).data
    },
    retry: false,
  })
  if (query.isPending) return <p role='status'>{t('Loading...')}</p>
  if (query.isError || !query.data) {
    return (
      <div role='alert' className='space-y-2 text-sm'>
        <p>{t('Failed to load payment flow')}</p>
        <Button
          size='sm'
          variant='outline'
          onClick={() => void query.refetch()}
        >
          {t('Retry')}
        </Button>
      </div>
    )
  }
  return <RechargeTrace trace={query.data} />
}
