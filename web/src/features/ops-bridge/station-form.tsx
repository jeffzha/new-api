import { zodResolver } from '@hookform/resolvers/zod'
import { PencilEdit02Icon } from '@hugeicons/core-free-icons'
import { HugeiconsIcon } from '@hugeicons/react'
import { useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { useForm, useWatch } from 'react-hook-form'
import { useTranslation } from 'react-i18next'
import { z } from 'zod'

import { Dialog } from '@/components/dialog'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import {
  Field,
  FieldGroup,
  FieldLabel,
  FieldDescription,
  FieldError,
} from '@/components/ui/field'
import { Input } from '@/components/ui/input'
import {
  SecureVerificationDialog,
  useSecureVerification,
} from '@/features/auth/secure-verification'

import {
  type BridgeStatus,
  verifyStationKey,
  saveStation,
  testStationConnection,
} from './api'

export function StationForm({
  connection: c,
}: {
  connection: NonNullable<BridgeStatus['connection']>
}) {
  const { t } = useTranslation()
  const client = useQueryClient()
  const verification = useSecureVerification()
  const [message, setMessage] = useState('')
  const [busy, setBusy] = useState(false)
  const [open, setOpen] = useState(false)
  const consoleURL = c.console_url ?? ''
  const schema = z.object({
    console_url: z
      .string()
      .trim()
      .refine(
        (value) =>
          (!value && !consoleURL) ||
          /^https:\/\/[^/?#@\s]+(?:\/test)?\/?$/.test(value),
        t('Use the HTTPS base URL without the API path.')
      ),
    url: z
      .string()
      .trim()
      .refine(
        (value) =>
          /^https:\/\/[^/?#@\s]+\/?$/.test(value) ||
          (!!c.url && value === c.url),
        t('Use the HTTPS base URL without the API path.')
      ),
    gateway: z
      .string()
      .trim()
      .regex(/^[a-zA-Z0-9][a-zA-Z0-9._-]{0,159}$/, t('Check the station ID.')),
    secret: z
      .string()
      .trim()
      .max(512)
      .refine(
        (value) => (!value && c.configured) || value.length >= 16,
        t('Check the station secret.')
      ),
  })
  const {
    register,
    handleSubmit,
    reset,
    resetField,
    getValues,
    control,
    formState: { errors, isSubmitting },
  } = useForm({
    resolver: zodResolver(schema),
    defaultValues: {
      console_url: consoleURL,
      url: c.url ?? '',
      gateway: c.gateway,
      secret: '',
    },
  })
  const [testing, setTesting] = useState(false)
  const disabled = busy || isSubmitting || testing
  const enteringKey = !!useWatch({ control, name: 'secret' }).trim()
  const editingURL =
    useWatch({ control, name: 'console_url' }).trim() !== consoleURL
  const test = async () => {
    setMessage('')
    setTesting(true)
    try {
      setMessage(
        (await testStationConnection())
          ? t('Connection successful')
          : t('Connection failed')
      )
    } catch {
      setMessage(t('Connection failed'))
    } finally {
      setTesting(false)
    }
  }
  const check = async () => {
    const secret = getValues('secret').trim()
    if (!secret || disabled) return
    setBusy(true)
    setMessage('')
    resetField('secret')
    try {
      setMessage(
        (await verifyStationKey(secret))
          ? t('Key matches')
          : t('Key does not match')
      )
    } catch {
      setMessage(t('Check the connection'))
    } finally {
      setBusy(false)
    }
  }
  const submit = handleSubmit(async ({ url, gateway, secret, console_url }) => {
    setMessage('')
    const context = {
      url,
      gateway,
      ...(console_url ? { console_url } : {}),
      revision: c.revision ?? 'environment',
    }
    try {
      const proof = await verification.requestVerification({
        scope: 'ops.station.write',
        context,
        title: t('Verify and save'),
        description: t('Verify your identity to update the OPS connection.'),
      })
      if (!proof) return
      const result = await saveStation(
        { ...context, secret },
        proof.proof_token
      )
      if (result === 'saved') {
        setOpen(false)
        setMessage(t('OPS connection saved'))
        await client.invalidateQueries({ queryKey: ['ops-bridge'] })
        return
      }
      if (result === 'conflict') {
        setMessage(t('The station binding has changed. Refresh this page.'))
      } else if (result === 'storage') {
        setMessage(
          t('Could not save the key securely. Check the server configuration.')
        )
      } else {
        setMessage(
          t(
            'OPS verification failed. Check the address, ID, secret and model read permission.'
          )
        )
      }
    } catch {
      setMessage(t('Check the connection'))
    } finally {
      resetField('secret')
    }
  })
  return (
    <>
      <div className='flex flex-col gap-4'>
        <div className='flex flex-wrap items-center gap-2'>
          <h3 className='font-semibold'>{t('TokenOps connection')}</h3>
          <Button
            type='button'
            variant='ghost'
            size='icon-sm'
            aria-label={t('Edit OPS connection')}
            title={t('Edit OPS connection')}
            disabled={disabled}
            onClick={() => {
              reset({
                url: c.url ?? '',
                gateway: c.gateway,
                console_url: consoleURL,
                secret: '',
              })
              setMessage('')
              setOpen(true)
            }}
          >
            <HugeiconsIcon icon={PencilEdit02Icon} />
          </Button>
          {c.configured && (
            <Button
              type='button'
              variant='outline'
              size='sm'
              className='ms-auto'
              title={t(
                'Read the OPS model list with the saved key. No changes will be made.'
              )}
              onClick={test}
              disabled={disabled}
            >
              {testing ? t('Testing...') : t('Test Connection')}
            </Button>
          )}
          {!open && message && (
            <span role='status' className='text-sm'>
              {message}
            </span>
          )}
        </div>
        <dl className='grid gap-4 text-sm sm:grid-cols-2 lg:grid-cols-3'>
          <div>
            <dt className='text-muted-foreground'>
              {consoleURL ? t('OPS console URL') : t('OPS base URL')}
            </dt>
            <dd className='mt-1 break-all'>
              {consoleURL ? (
                <a
                  className='text-primary underline underline-offset-4'
                  target='_blank'
                  rel='noreferrer'
                  href={consoleURL}
                >
                  {consoleURL}
                </a>
              ) : (
                c.url || '—'
              )}
            </dd>
          </div>
          <div>
            <dt className='text-muted-foreground'>{t('Station ID')}</dt>
            <dd className='mt-1 break-all'>{c.gateway || '—'}</dd>
          </div>
          <div>
            <dt className='text-muted-foreground'>{t('OPS station secret')}</dt>
            <dd className='mt-1 flex flex-wrap items-center gap-2'>
              {c.configured && <code>********</code>}
              {c.configured
                ? t('Station key configured')
                : t('Ops connection disabled')}
            </dd>
          </div>
        </dl>
        {c.partial_rollout && c.rotation_pending && (
          <Alert>
            <AlertDescription>
              {t(
                'The new key is saved. Update the other services before the old key expires.'
              )}
            </AlertDescription>
          </Alert>
        )}
      </div>
      <Dialog
        open={open}
        title={t('Edit OPS connection')}
        onOpenChange={(next) => {
          if (!next && !disabled) {
            reset()
            setMessage('')
            setOpen(false)
          }
        }}
      >
        <form
          onSubmit={submit}
          onChange={() => setMessage('')}
          className='flex flex-col gap-4'
          autoComplete='off'
        >
          <FieldGroup className='grid items-start gap-5 lg:grid-cols-2'>
            {c.configured ? (
              <Field data-invalid={!!errors.console_url}>
                <FieldLabel htmlFor='ops-console'>
                  {t('OPS console URL')}
                </FieldLabel>
                <Input
                  type='url'
                  id='ops-console'
                  {...register('console_url')}
                  aria-invalid={!!errors.console_url}
                  maxLength={512}
                  disabled={disabled}
                  placeholder='https://ops.example.com'
                />
                <FieldDescription>
                  {t(
                    'Open OPS here. The gateway uses a separate service address.'
                  )}
                </FieldDescription>
                <FieldError>{errors.console_url?.message}</FieldError>
              </Field>
            ) : (
              <Field data-invalid={!!errors.url}>
                <FieldLabel htmlFor='ops-url'>{t('OPS base URL')}</FieldLabel>
                <Input
                  id='ops-url'
                  type='url'
                  readOnly={!!c.url}
                  disabled={disabled}
                  {...register('url')}
                  placeholder='https://ops.example.com'
                  maxLength={512}
                  aria-invalid={!!errors.url}
                  required
                />
                <FieldDescription>
                  <code>OPS_PUSH_URL ← OPS_BASE_URL</code>
                  <br />
                  {t('Use the HTTPS base URL without the API path.')}
                </FieldDescription>
                <FieldError>{errors.url?.message}</FieldError>
              </Field>
            )}
            <Field data-invalid={!!errors.gateway}>
              <FieldLabel htmlFor='ops-gateway'>{t('Station ID')}</FieldLabel>
              <Input
                id='ops-gateway'
                readOnly={!!c.gateway}
                disabled={disabled}
                {...register('gateway')}
                placeholder='gw-east-01'
                maxLength={160}
                aria-invalid={!!errors.gateway}
                required
              />
              <FieldDescription>
                {!c.configured && (
                  <>
                    <code>OPS_PUSH_KEY_ID ← OPS_GATEWAY_ID</code>
                    <br />
                  </>
                )}
                {t(
                  'In OPS, open Station access and copy the station ID shown under its name.'
                )}
              </FieldDescription>
              <FieldError>{errors.gateway?.message}</FieldError>
            </Field>
            <Field data-invalid={!!errors.secret} className='lg:col-span-2'>
              <FieldLabel htmlFor='ops-secret'>
                {t('OPS station secret')}
              </FieldLabel>
              <Input
                type='password'
                id='ops-secret'
                autoComplete='new-password'
                disabled={disabled}
                {...register('secret')}
                aria-invalid={!!errors.secret}
                placeholder={
                  c.configured
                    ? t('Leave blank to keep the current key')
                    : t('Station key')
                }
                maxLength={512}
                required={!c.configured}
              />
              <FieldDescription>
                {!c.configured && (
                  <>
                    <code>OPS_PUSH_SECRET ← OPS_STATION_SECRET</code>
                    <br />
                  </>
                )}
                {t(
                  'Copy the one-time secret after issuing or rotating the station credential in OPS. Do not use a model API key or user token.'
                )}
              </FieldDescription>
              <FieldError>{errors.secret?.message}</FieldError>
            </Field>
          </FieldGroup>
          {c.partial_rollout && enteringKey && (
            <Alert>
              <AlertDescription>
                {t(
                  'Before rotating, allow both keys in OPS until all services use the new key.'
                )}
              </AlertDescription>
            </Alert>
          )}
          <div className='flex flex-wrap items-center gap-3'>
            <Button
              type='submit'
              disabled={disabled || (!enteringKey && !editingURL)}
            >
              {t('Verify and save')}
            </Button>
            {c.configured && (
              <Button
                type='button'
                variant='outline'
                disabled={disabled || !enteringKey}
                onClick={check}
              >
                {t('Verify station key')}
              </Button>
            )}
            <span role='status' className='text-sm'>
              {message}
            </span>
          </div>
        </form>
        <SecureVerificationDialog {...verification.dialogProps} />
      </Dialog>
    </>
  )
}
