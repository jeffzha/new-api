import { useMutation, useQueryClient } from '@tanstack/react-query'
import { useId, useState } from 'react'
import { useTranslation } from 'react-i18next'

import { ConfirmDialog } from '@/components/confirm-dialog'
import {
  Field,
  FieldDescription,
  FieldError,
  FieldGroup,
  FieldLabel,
} from '@/components/ui/field'
import { Input } from '@/components/ui/input'

import { saveHealth, when, type Run } from './api'
import { Status } from './status'

export function DetectionRunSummary(props: { run: Run }) {
  const { t } = useTranslation()
  return (
    <dl className='grid min-w-0 grid-cols-[auto_minmax(0,1fr)] gap-x-3 gap-y-1 text-sm'>
      <dt className='text-muted-foreground'>{t('ID')}</dt>
      <dd className='min-w-0 break-words'>#{props.run.id}</dd>
      <dt className='text-muted-foreground'>{t('Channel and model')}</dt>
      <dd className='min-w-0 break-words'>
        {props.run.model} · #{props.run.channel_id}
      </dd>
      <dt className='text-muted-foreground'>{t('Time')}</dt>
      <dd className='min-w-0 break-words'>{when(props.run.created_at)}</dd>
      <dt className='text-muted-foreground'>{t('Endpoint')}</dt>
      <dd className='min-w-0 break-words'>{props.run.endpoint}</dd>
      <dt className='text-muted-foreground'>{t('Status')}</dt>
      <dd className='min-w-0'>
        <Status state={props.run.state} />
      </dd>
      {props.run.reason && (
        <>
          <dt className='text-muted-foreground'>{t('Latest failure')}</dt>
          <dd className='min-w-0 break-words'>
            {props.run.status_code || ''} {t(props.run.reason)}
          </dd>
        </>
      )}
      {props.run.request_id && (
        <>
          <dt className='text-muted-foreground'>{t('Request ID')}</dt>
          <dd className='min-w-0 font-mono text-xs break-all'>
            {props.run.request_id}
          </dd>
        </>
      )}
      {props.run.upstream_task_id && (
        <>
          <dt className='text-muted-foreground'>{t('Upstream Task ID')}</dt>
          <dd className='min-w-0 font-mono text-xs break-all'>
            {props.run.upstream_task_id}
          </dd>
        </>
      )}
    </dl>
  )
}

export function ReconcileDialog(props: { run: Run; onClose: () => void }) {
  const { t } = useTranslation()
  const [cost, setCost] = useState('')
  const costId = useId()
  const [whole, fraction = ''] = cost.split('.')
  const actualMicro =
    Number(whole) * 1_000_000 + Number(fraction.padEnd(6, '0'))
  const validCost =
    /^\d+(?:\.\d{1,6})?$/.test(cost) &&
    Number.isSafeInteger(actualMicro) &&
    actualMicro <= 1e12
  const client = useQueryClient()
  const settle = useMutation({
    mutationFn: () =>
      saveHealth(
        '/reconcile',
        { id: props.run.id, actual_micro: actualMicro },
        'post'
      ),
    onSuccess: () => {
      void client.invalidateQueries({ queryKey: ['model-health'] })
      props.onClose()
    },
  })
  return (
    <ConfirmDialog
      open
      onOpenChange={(open) => {
        if (!open && !settle.isPending) props.onClose()
      }}
      title={t('Verify detection cost')}
      desc={t(
        'The last detection has no confirmed final result. Verify that the original request has ended and check its charge before allowing another paid detection. Verification does not send a new request, charge again, or change wallet balances or OPS fees.'
      )}
      confirmText={t('Reconcile')}
      disabled={!validCost}
      isLoading={settle.isPending}
      className='max-h-[90dvh] overflow-y-auto'
      handleConfirm={() => {
        if (validCost) settle.mutate()
      }}
    >
      <DetectionRunSummary run={props.run} />
      {settle.isError && (
        <p role='alert' className='text-destructive text-sm'>
          {t('Operation failed')}
        </p>
      )}
      <FieldGroup>
        <Field data-invalid={cost !== '' && !validCost}>
          <FieldLabel htmlFor={costId}>{t('Verified cost (CNY)')}</FieldLabel>
          <FieldDescription id={`${costId}-help`}>
            {t(
              'Enter the final charge confirmed in the original detection billing record. Enter 0 only after confirming there was no charge. If the result or charge is unknown, cancel and keep it pending.'
            )}
          </FieldDescription>
          <Input
            id={costId}
            type='number'
            min='0'
            max='1000000'
            step='0.000001'
            value={cost}
            disabled={settle.isPending}
            aria-invalid={cost !== '' && !validCost}
            aria-describedby={`${costId}-help${cost !== '' && !validCost ? ` ${costId}-error` : ''}`}
            onChange={(event) => setCost(event.target.value)}
          />
          {cost !== '' && !validCost && (
            <FieldError id={`${costId}-error`}>
              {t(
                'Enter an amount from 0 to 1000000 CNY with at most six decimal places'
              )}
            </FieldError>
          )}
        </Field>
      </FieldGroup>
    </ConfirmDialog>
  )
}
