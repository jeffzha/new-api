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
import { Link } from '@tanstack/react-router'
import {
  Activity,
  BadgePercent,
  KeyRound,
  Layers,
  Users,
  Wallet,
} from 'lucide-react'
import { useTranslation } from 'react-i18next'

import { LanguageSwitcher } from '@/components/language-switcher'
import { ThemeSwitch } from '@/components/theme-switch'
import { Skeleton } from '@/components/ui/skeleton'
import { useSystemConfig } from '@/hooks/use-system-config'
import { getLobeIcon } from '@/lib/lobe-icon'

import '@/styles/auth-entry.css'

type AuthLayoutProps = {
  children: React.ReactNode
  variant?: 'default' | 'sign-in'
  portal?: 'platform' | 'agency'
}

export function AuthLayout({
  children,
  variant = 'default',
  portal = 'platform',
}: AuthLayoutProps) {
  const { t } = useTranslation()
  const { systemName, logo, loading } = useSystemConfig()
  const authBrandName =
    systemName === '\u7b97\u529b\u805a\u5408\u5e73\u53f0'
      ? t('LLM Token Aggregation and Scheduling Platform')
      : systemName

  if (variant === 'sign-in') {
    const agency = portal === 'agency'
    const topics = agency
      ? ([
          [Users, t('Customer accounts')],
          [BadgePercent, t('Pricing policies')],
          [Wallet, t('Commission settlement')],
        ] as const)
      : ([
          [Layers, t('Model Square')],
          [KeyRound, t('API Keys')],
          [Activity, t('Usage Logs')],
        ] as const)
    return (
      <div className='auth-entry'>
        <aside className='auth-entry-brand'>
          <header className='auth-entry-brand-header'>
            <Link
              to='/'
              className='flex min-w-0 items-center gap-3 transition-opacity hover:opacity-80'
            >
              {loading ? (
                <Skeleton className='size-10 rounded-lg' />
              ) : (
                <img
                  src={logo}
                  alt={t('Logo')}
                  className='size-10 shrink-0 rounded-lg object-contain'
                />
              )}
              {loading ? (
                <Skeleton className='h-6 w-28' />
              ) : (
                <span className='text-xl font-semibold wrap-anywhere'>
                  {authBrandName}
                </span>
              )}
            </Link>
          </header>
          <div className='auth-entry-brand-body'>
            <div className='auth-entry-wordmark'>
              <span className='auth-entry-index'>
                {agency ? '02 / AGENCY' : '01 / API'}
              </span>
              <h2>{authBrandName}</h2>
            </div>
            <div className='auth-entry-network' aria-hidden='true'>
              <div className='auth-entry-provider-row'>
                {[
                  ['DeepSeek.Color', 'DeepSeek'],
                  ['Qwen.Color', 'Qwen'],
                  ['Doubao.Color', 'Doubao'],
                ].map(([icon, name]) => (
                  <div className='auth-entry-provider' key={name}>
                    {getLobeIcon(icon, 30)}
                    <span>{name}</span>
                  </div>
                ))}
              </div>
              <div className='auth-entry-connections'>
                <i />
                <i />
                <i />
              </div>
              <div className='auth-entry-core'>
                <img src={logo} alt='' width={64} height={64} />
                <span>{agency ? 'Hub' : 'API'}</span>
              </div>
              <div className='auth-entry-connections auth-entry-connections-bottom'>
                <i />
                <i />
                <i />
              </div>
              <div className='auth-entry-provider-row'>
                {[
                  ['Zhipu.Color', 'Zhipu'],
                  ['Kimi', 'Kimi'],
                  ['Minimax.Color', 'MiniMax'],
                ].map(([icon, name]) => (
                  <div className='auth-entry-provider' key={name}>
                    {getLobeIcon(icon, 30)}
                    <span>{name}</span>
                  </div>
                ))}
              </div>
            </div>
            <ul className='auth-entry-capabilities'>
              {topics.map(([Icon, label]) => (
                <li key={label}>
                  <Icon size={18} strokeWidth={1.75} aria-hidden='true' />
                  <span>{label}</span>
                </li>
              ))}
            </ul>
          </div>
          <div className='auth-entry-brand-footer'>
            <span>NEW API</span>
            <span>QuantumNous</span>
          </div>
        </aside>
        <div className='auth-entry-main'>
          <div className='auth-entry-tools'>
            <LanguageSwitcher />
            <ThemeSwitch />
          </div>
          <main className='auth-entry-content'>
            <div className='auth-entry-form'>{children}</div>
          </main>
          <footer className='auth-entry-footer'>
            <span>{authBrandName}</span>
            <span className='mx-2' aria-hidden='true'>
              ·
            </span>
            <span>Powered by New API</span>
          </footer>
        </div>
      </div>
    )
  }

  return (
    <div className='relative grid h-svh max-w-none'>
      <Link
        to='/'
        className='absolute top-4 left-4 z-10 flex items-center gap-2 transition-opacity hover:opacity-80 sm:top-8 sm:left-8'
      >
        <div className='relative h-8 w-8'>
          {loading ? (
            <Skeleton className='absolute inset-0 rounded-full' />
          ) : (
            <img
              src={logo}
              alt={t('Logo')}
              className='h-8 w-8 rounded-full object-cover'
            />
          )}
        </div>
        {loading ? (
          <Skeleton className='h-6 w-24' />
        ) : (
          <h1 className='min-w-0 text-xl font-medium wrap-anywhere'>
            {authBrandName}
          </h1>
        )}
      </Link>
      <div className='container flex items-center pt-16 sm:pt-0'>
        <div className='mx-auto flex w-full flex-col justify-center space-y-2 px-4 py-8 sm:w-[480px] sm:p-8'>
          {children}
        </div>
      </div>
    </div>
  )
}
