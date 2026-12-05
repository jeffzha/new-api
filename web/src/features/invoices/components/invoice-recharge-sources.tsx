import { useTranslation } from 'react-i18next'

import {
  Accordion,
  AccordionContent,
  AccordionItem,
  AccordionTrigger,
} from '@/components/ui/accordion'
import { RechargeTrace } from '@/features/wallet/components/recharge-trace'

import type { InvoiceLine } from '../types'

export function InvoiceRechargeSources(props: { lines: InvoiceLine[] }) {
  const { t } = useTranslation()
  return (
    <section className='min-w-0 space-y-4' aria-label={t('Invoice sources')}>
      <div className='flex items-center gap-2'>
        <h4 className='text-sm font-medium'>{t('Invoice sources')}</h4>
        <span className='text-muted-foreground bg-muted flex size-5 items-center justify-center rounded text-xs tabular-nums'>
          {props.lines.length}
        </span>
      </div>
      {props.lines.length === 0 && (
        <p className='text-muted-foreground text-sm'>
          {t('No invoice sources')}
        </p>
      )}
      <Accordion defaultValue={props.lines.length ? [props.lines[0].id] : []}>
        {props.lines.map((line, index) => (
          <AccordionItem
            key={line.id}
            value={line.id}
            className='min-w-0 border-t last:border-b'
          >
            <AccordionTrigger className='gap-3 py-3 hover:no-underline'>
              <span className='grid min-w-0 flex-1 grid-cols-[minmax(0,1fr)_auto] items-start gap-3'>
                <span className='min-w-0 space-y-1'>
                  <span className='block text-sm font-medium'>
                    {t('Recharge source {{index}}', { index: index + 1 })}
                  </span>
                  <span className='text-muted-foreground block font-mono text-xs break-all'>
                    {line.source_trade_no}
                  </span>
                </span>
                <span className='space-y-1 text-right'>
                  <span className='text-muted-foreground block text-xs'>
                    {t('Application amount')}
                  </span>
                  <strong className='text-primary block text-base tabular-nums'>{`¥${line.allocated}`}</strong>
                </span>
              </span>
            </AccordionTrigger>
            <AccordionContent className='pt-1 pb-4'>
              {line.recharge ? (
                <RechargeTrace trace={line.recharge} />
              ) : (
                <p className='text-muted-foreground text-xs'>
                  {t('Paid')} {`¥${line.paid}`} / {t('Not recorded')}
                </p>
              )}
            </AccordionContent>
          </AccordionItem>
        ))}
      </Accordion>
    </section>
  )
}
