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
import { Link, useSearch } from '@tanstack/react-router'
import { Building2, ShieldCheck } from 'lucide-react'
import { useState } from 'react'
import { useTranslation } from 'react-i18next'

import { Button } from '@/components/ui/button'
import { useStatus } from '@/hooks/use-status'
import { getAgencyCenterUrl } from '@/lib/agency-center'
import { useAuthStore } from '@/stores/auth-store'

import { AuthLayout } from '../auth-layout'
import { TermsFooter } from '../components/terms-footer'
import { UserAuthForm } from './components/user-auth-form'

export function SignIn() {
  const { t } = useTranslation()
  const { redirect, mode } = useSearch({ from: '/(auth)/sign-in' })
  const { status } = useStatus()
  const user = useAuthStore((state) => state.auth.user)
  const [pending, setPending] = useState(false)
  const agencyEntry = mode === 'agency'
  const loginMode = agencyEntry ? 'agency' : 'platform'
  let destination = redirect
  if (agencyEntry) {
    destination = '/agency/?platform_login=1'
  }

  return (
    <AuthLayout variant='sign-in'>
      <div className='w-full space-y-6'>
        <div className='space-y-5 pb-2'>
          <span className='bg-primary/10 text-primary inline-flex size-12 shrink-0 items-center justify-center rounded-lg'>
            {agencyEntry ? (
              <Building2 aria-hidden='true' className='size-6' />
            ) : (
              <ShieldCheck aria-hidden='true' className='size-6' />
            )}
          </span>
          <div className='min-w-0 space-y-1.5'>
            <h1 className='text-[28px] font-semibold tracking-normal'>
              {agencyEntry ? t('Agency Center') : t('Sign in')}
            </h1>
            <p className='text-muted-foreground text-sm'>
              {t('Welcome back!')}
            </p>
          </div>
        </div>

        {agencyEntry && user?.role === 100 && (
          <Button
            variant='outline'
            disabled={pending}
            className='h-11 w-full gap-2'
            onClick={() => window.location.assign(getAgencyCenterUrl(true))}
          >
            <ShieldCheck aria-hidden='true' />
            {t('Continue with platform session')}
          </Button>
        )}
        <UserAuthForm
          key={loginMode}
          loginMode={loginMode}
          redirectTo={destination}
          onPendingChange={setPending}
        />

        {!agencyEntry &&
          !status?.self_use_mode_enabled &&
          status?.register_enabled !== false && (
            <p className='text-muted-foreground border-t pt-5 text-center text-sm'>
              {t("Don't have an account?")}{' '}
              <Link
                to='/sign-up'
                className='text-primary font-medium underline-offset-4 hover:underline'
              >
                {t('Sign up')}
              </Link>
            </p>
          )}

        <TermsFooter
          variant='sign-in'
          status={status}
          className='text-center'
        />
      </div>
    </AuthLayout>
  )
}
