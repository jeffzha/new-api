import { BadgePercent, ShieldCheck, Sparkles, Tag } from 'lucide-react'
import { useState } from 'react'
import { useTranslation } from 'react-i18next'

import { Dialog } from '@/components/dialog'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'

import type { PricingModel } from '../types'

export function CustomerPricingNotice(props: { models?: PricingModel[] }) {
  const { t } = useTranslation()
  const [open, setOpen] = useState(false)
  const models = (props.models ?? [])
    .filter((model) => model.sales_bps != null)
    .sort((a, b) => a.model_name.localeCompare(b.model_name))

  return (
    <>
      <Alert className='border-primary/25 from-primary/[0.08] via-primary/[0.04] to-background bg-gradient-to-r shadow-sm'>
        <Tag className='text-primary' aria-hidden='true' />
        <AlertDescription className='flex flex-wrap items-center gap-x-3 gap-y-1.5'>
          <span className='text-foreground font-semibold'>
            {t('You are using agency-exclusive pricing.')}
          </span>
          <span className='text-muted-foreground'>
            {t(
              "Prices are calculated using your agency's sales policy. Switching groups only filters available models and does not change your exclusive price."
            )}
          </span>
          <Button
            type='button'
            variant='link'
            size='sm'
            className='h-auto gap-1 px-0 font-semibold'
            onClick={() => setOpen(true)}
          >
            <Sparkles className='size-4' aria-hidden='true' />
            {t('View exclusive pricing')}
          </Button>
        </AlertDescription>
      </Alert>

      <Dialog
        open={open}
        onOpenChange={setOpen}
        title={
          <span className='flex items-center gap-2.5 text-lg font-semibold'>
            <span className='bg-primary/10 text-primary flex size-9 items-center justify-center rounded-xl'>
              <BadgePercent className='size-5' aria-hidden='true' />
            </span>
            {t('Agency-exclusive pricing details')}
          </span>
        }
        description={t(
          'The coefficient is relative to the platform standard price. For example, 80% means you pay 80% of the standard price.'
        )}
        contentHeight='min(520px, calc(100dvh - 14rem))'
        contentClassName='sm:max-w-4xl sm:rounded-2xl sm:p-7'
        headerClassName='border-b pb-4'
        descriptionClassName='max-w-2xl leading-6'
        bodyClassName='h-full space-y-4 py-2'
      >
        <div className='grid gap-3 sm:grid-cols-2'>
          <div className='bg-muted/35 flex items-center gap-3 rounded-xl border p-3.5'>
            <span className='bg-primary/10 text-primary flex size-9 items-center justify-center rounded-lg'>
              <Tag className='size-4' aria-hidden='true' />
            </span>
            <div>
              <p className='text-muted-foreground text-xs'>
                {t('Exclusive models')}
              </p>
              <p className='font-semibold'>
                {t('{{count}} models', { count: models.length })}
              </p>
            </div>
          </div>
          <div className='bg-muted/35 flex items-center gap-3 rounded-xl border p-3.5'>
            <span className='flex size-9 items-center justify-center rounded-lg bg-emerald-500/10 text-emerald-600 dark:text-emerald-400'>
              <ShieldCheck className='size-4' aria-hidden='true' />
            </span>
            <div>
              <p className='text-muted-foreground text-xs'>
                {t('Pricing basis')}
              </p>
              <p className='font-semibold'>
                {t('Platform standard price × agency sales coefficient')}
              </p>
            </div>
          </div>
        </div>
        <div
          role='region'
          aria-label={t('Agency pricing model list')}
          className='bg-background min-h-0 overflow-x-auto rounded-xl border shadow-xs'
        >
          <Table withContainer={false} className='table-fixed'>
            <TableHeader className='bg-muted/95 sticky top-0 z-10 backdrop-blur'>
              <TableRow>
                <TableHead className='w-[43%] [overflow-wrap:anywhere] whitespace-normal'>
                  {t('Model')}
                </TableHead>
                <TableHead className='w-[26%] text-right [overflow-wrap:anywhere] whitespace-normal'>
                  {t('Exclusive price coefficient')}
                </TableHead>
                <TableHead className='text-right [overflow-wrap:anywhere] whitespace-normal'>
                  {t('Compared with standard price')}
                </TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {models.length > 0 ? (
                models.map((model) => {
                  const salesBps = model.sales_bps ?? 10000
                  const coefficient = salesBps / 100
                  const discount = 100 - coefficient
                  return (
                    <TableRow key={model.model_name}>
                      <TableCell className='py-3 font-medium [overflow-wrap:anywhere] whitespace-normal'>
                        {model.model_name}
                      </TableCell>
                      <TableCell className='text-right'>
                        <Badge
                          variant='secondary'
                          className='text-primary px-1 text-xs! font-semibold sm:px-3'
                        >
                          {coefficient.toFixed(2)}%
                        </Badge>
                      </TableCell>
                      <TableCell className='text-right font-medium [overflow-wrap:anywhere] whitespace-normal text-emerald-600 dark:text-emerald-400'>
                        {discount > 0
                          ? t('Save {{value}}%', { value: discount.toFixed(2) })
                          : '\u2014'}
                      </TableCell>
                    </TableRow>
                  )
                })
              ) : (
                <TableRow>
                  <TableCell
                    colSpan={3}
                    className='text-muted-foreground py-8 text-center'
                  >
                    {t('No agency model discounts available.')}
                  </TableCell>
                </TableRow>
              )}
            </TableBody>
          </Table>
        </div>
      </Dialog>
    </>
  )
}

export function PricingUnavailable(props: { onRetry: () => void }) {
  const { t } = useTranslation()
  return (
    <Alert variant='destructive'>
      <AlertDescription>
        {t('Pricing is temporarily unavailable. Please try again.')}
        <Button variant='outline' size='sm' onClick={props.onRetry}>
          {t('Retry')}
        </Button>
      </AlertDescription>
    </Alert>
  )
}
