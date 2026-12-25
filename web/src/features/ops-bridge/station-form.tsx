import { zodResolver } from '@hookform/resolvers/zod'
import { useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { useForm } from 'react-hook-form'
import { useTranslation } from 'react-i18next'
import { z } from 'zod'

import { PasswordInput } from '@/components/password-input'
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

import { type BridgeStatus, verifyStationKey, saveStation } from './api'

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
  const schema = z.object({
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
    secret: z.string().trim().min(16, t('Check the station secret.')).max(512),
  })
  const {
    register,
    handleSubmit,
    resetField,
    getValues,
    formState: { errors, isSubmitting },
  } = useForm({
    resolver: zodResolver(schema),
    defaultValues: { url: c.url ?? '', gateway: c.gateway, secret: '' },
  })
  const disabled = busy || isSubmitting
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
  const submit = handleSubmit(async ({ url, gateway, secret }) => {
    setMessage('')
    const context = { url, gateway, revision: c.revision ?? 'environment' }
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
      <form
        onSubmit={submit}
        onChange={() => setMessage('')}
        className='flex flex-col gap-4 border-t pt-4'
        autoComplete='off'
      >
        <FieldGroup className='grid items-start gap-5 lg:grid-cols-2'>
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
              <code>OPS_PUSH_KEY_ID ← OPS_GATEWAY_ID</code>
              <br />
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
            <PasswordInput
              id='ops-secret'
              autoComplete='new-password'
              disabled={disabled}
              {...register('secret')}
              aria-invalid={!!errors.secret}
              placeholder={t('Station key')}
              maxLength={512}
              required
            />
            <FieldDescription>
              <code>OPS_PUSH_SECRET ← OPS_STATION_SECRET</code>
              <br />
              {t(
                'Copy the one-time secret after issuing or rotating the station credential in OPS. Do not use a model API key or user token.'
              )}
            </FieldDescription>
            <FieldError>{errors.secret?.message}</FieldError>
          </Field>
        </FieldGroup>
        {c.configured && (
          <p className='text-muted-foreground text-sm'>
            {t(
              'The address and ID are bound to this station. To rotate the key, enter only the new secret.'
            )}
          </p>
        )}
        {c.partial_rollout && (
          <p className='text-destructive text-sm'>
            {t(
              'Some workers still use the original key. Keep both keys valid until the upgrade is complete.'
            )}
          </p>
        )}
        <div className='flex flex-wrap items-center gap-3'>
          <Button type='submit' disabled={disabled}>
            {t('Verify and save')}
          </Button>
          {c.configured && (
            <Button
              type='button'
              variant='outline'
              disabled={disabled}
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
    </>
  )
}
