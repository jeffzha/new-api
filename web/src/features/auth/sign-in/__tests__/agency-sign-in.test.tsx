import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  Outlet,
  RouterProvider,
} from '@tanstack/react-router'
import { act, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'

import { ThemeProvider } from '@/context/theme-provider'
import { api } from '@/lib/api'
import { statusQueryOptions, type StatusData } from '@/lib/status-query'
import { useAuthStore } from '@/stores/auth-store'
import { useSystemConfigStore } from '@/stores/system-config-store'

import { SignIn } from '..'

function renderAgencyLogin() {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  client.setQueryData<StatusData>(statusQueryOptions.queryKey, {
    password_login_enabled: true,
    register_enabled: false,
  })
  const root = createRootRoute({ component: Outlet })
  const auth = createRoute({
    getParentRoute: () => root,
    id: '(auth)',
    component: Outlet,
  })
  const signIn = createRoute({
    getParentRoute: () => auth,
    path: 'sign-in',
    component: SignIn,
    validateSearch: (search) => ({
      mode: search.mode === 'agency' ? ('agency' as const) : undefined,
      agency_signed_out: search.agency_signed_out === true ? true : undefined,
    }),
  })
  const otp = createRoute({
    getParentRoute: () => root,
    path: 'otp',
    component: () => <div>Verification required</div>,
  })
  const home = createRoute({
    getParentRoute: () => root,
    path: '/',
    component: () => null,
  })
  const router = createRouter({
    routeTree: root.addChildren([auth.addChildren([signIn]), otp, home]),
    history: createMemoryHistory({
      initialEntries: ['/sign-in?mode=agency&agency_signed_out=true'],
    }),
  })
  render(
    <QueryClientProvider client={client}>
      <ThemeProvider>
        <RouterProvider router={router} />
      </ThemeProvider>
    </QueryClientProvider>
  )
  return router
}

beforeEach(() => {
  vi.spyOn(window, 'scrollTo').mockImplementation(() => {})
  useAuthStore.getState().auth.reset('complete')
})
afterEach(() => {
  useAuthStore.getState().auth.reset('idle')
  useSystemConfigStore.setState(useSystemConfigStore.getInitialState())
  vi.restoreAllMocks()
})

it('links directly to the other login page without submitting or carrying credentials', async () => {
  const post = vi.spyOn(api, 'post')
  const user = userEvent.setup()
  const router = renderAgencyLogin()
  const account = await screen.findByLabelText('Account')
  await user.type(account, 'isolated-agency')
  expect(
    screen.getByRole('heading', { name: 'Agency Center', level: 1 })
  ).toBeVisible()
  const navigation = screen.getByRole('navigation', {
    name: 'Platform navigation',
  })
  const platformLink = within(navigation).getByRole('link', {
    name: 'Go to API Platform sign-in',
  })
  expect(platformLink).toHaveAttribute('href', '/sign-in')
  expect(platformLink).not.toHaveAttribute('aria-current')
  expect(platformLink.compareDocumentPosition(account)).toBe(
    Node.DOCUMENT_POSITION_FOLLOWING
  )
  expect(
    within(navigation).queryByText('Agency Center')
  ).not.toBeInTheDocument()
  platformLink.focus()
  await user.keyboard('{Enter}')
  expect(
    await screen.findByRole('heading', { name: 'API Platform', level: 1 })
  ).toBeVisible()
  expect(screen.getByLabelText('Account')).toHaveValue('')
  expect(router.state.location.search).not.toHaveProperty('mode', 'agency')
  const agencyLink = within(navigation).getByRole('link', {
    name: 'Go to Agency Center sign-in',
  })
  expect(agencyLink).toHaveAttribute(
    'href',
    '/sign-in?mode=agency&agency_signed_out=true'
  )
  expect(agencyLink).not.toHaveAttribute('aria-current')
  expect(
    agencyLink.compareDocumentPosition(screen.getByLabelText('Account'))
  ).toBe(Node.DOCUMENT_POSITION_FOLLOWING)
  await user.click(agencyLink)
  expect(
    await screen.findByRole('heading', { name: 'Agency Center', level: 1 })
  ).toBeVisible()
  expect(post).not.toHaveBeenCalled()
})

it('shows the updated platform brand once on the auth page', async () => {
  const config = useSystemConfigStore.getState()
  config.setConfig({
    systemName: '\u7b97\u529b\u805a\u5408\u5e73\u53f0',
  })
  config.setLoading(false)
  renderAgencyLogin()
  const brandName = 'LLM Token Aggregation and Scheduling Platform'
  expect(await screen.findByText(brandName, { exact: true })).toBeVisible()
  expect(screen.getByRole('link', { name: brandName })).toHaveAttribute(
    'href',
    '/'
  )
})

it('uses one server-resolved login form and preserves MFA before root agency entry', async () => {
  const post = vi.spyOn(api, 'post').mockResolvedValue({
    data: {
      success: true,
      data: {
        require_verification: true,
        flow_token: 'isolated-login-challenge',
        expires_at: Math.floor(Date.now() / 1000) + 300,
        methods: [{ method: '2fa', available: true }],
      },
    },
  })
  const user = userEvent.setup()
  renderAgencyLogin()
  await user.type(await screen.findByLabelText('Account'), 'dedicated-admin')
  expect(screen.queryByRole('tab')).not.toBeInTheDocument()
  await user.type(
    screen.getByLabelText('Password', { exact: true }),
    'isolated-password'
  )
  await user.click(screen.getByRole('button', { name: /^Sign in$/ }))
  await screen.findByText('Verification required')
  expect(post).toHaveBeenCalledWith(
    '/api/user/agency-login?turnstile=',
    { username: 'dedicated-admin', password: 'isolated-password' },
    { skipAuthRefresh: true }
  )
  expect(post).toHaveBeenCalledTimes(1)
  expect(useAuthStore.getState().auth.user).toBeNull()
  expect(
    useAuthStore.getState().auth.pendingLoginVerification?.redirectTo
  ).toBe('/agency/?platform_login=1')
})

it('offers explicit existing-root continuation but does not automatically re-enter after logout', async () => {
  useAuthStore
    .getState()
    .auth.setUser({ id: 1, username: 'isolated-root', role: 100 })
  const post = vi.spyOn(api, 'post')
  const router = renderAgencyLogin()
  expect(
    await screen.findByRole('button', {
      name: 'Continue with platform session',
    })
  ).toBeVisible()
  expect(screen.queryByRole('tab')).not.toBeInTheDocument()
  expect(router.state.location.pathname).toBe('/sign-in')
  expect(post).not.toHaveBeenCalled()
})

it('does not offer root-session continuation to an ordinary user', async () => {
  useAuthStore
    .getState()
    .auth.setUser({ id: 2, username: 'isolated-user', role: 1 })
  renderAgencyLogin()
  await screen.findByLabelText('Account')
  expect(
    screen.queryByRole('button', { name: 'Continue with platform session' })
  ).not.toBeInTheDocument()
})

it('shows credential failure without trying another endpoint or creating a session', async () => {
  const post = vi.spyOn(api, 'post').mockResolvedValue({
    data: { success: false, message: 'Invalid username or password' },
  })
  const user = userEvent.setup()
  const router = renderAgencyLogin()
  await user.type(await screen.findByLabelText('Account'), 'dedicated-agency')
  await user.type(
    screen.getByLabelText('Password', { exact: true }),
    'isolated-password'
  )
  await user.click(screen.getByRole('button', { name: /^Sign in$/ }))
  await waitFor(() => expect(post).toHaveBeenCalledTimes(1))
  await waitFor(() =>
    expect(screen.getByRole('button', { name: /^Sign in$/ })).toBeEnabled()
  )
  expect(post.mock.calls[0][0]).toBe('/api/user/agency-login?turnstile=')
  expect(router.state.location.pathname).toBe('/sign-in')
  expect(useAuthStore.getState().auth.user).toBeNull()
})

it('locks submitted fields and prevents duplicate submission until the request finishes', async () => {
  let finish!: (value: { data: { success: boolean; message: string } }) => void
  const response = new Promise<{ data: { success: boolean; message: string } }>(
    (resolve) => {
      finish = resolve
    }
  )
  const post = vi.spyOn(api, 'post').mockReturnValue(response)
  const user = userEvent.setup()
  renderAgencyLogin()
  await user.type(await screen.findByLabelText('Account'), 'dedicated-admin')
  await user.type(
    screen.getByLabelText('Password', { exact: true }),
    'isolated-password'
  )
  await user.click(screen.getByRole('button', { name: /^Sign in$/ }))
  await waitFor(() => expect(screen.getByLabelText('Account')).toBeDisabled())
  expect(screen.getByLabelText('Password', { exact: true })).toBeDisabled()
  expect(
    within(
      screen.getByRole('navigation', { name: 'Platform navigation' })
    ).queryByRole('link')
  ).not.toBeInTheDocument()
  await user.click(screen.getByRole('button', { name: /^Sign in$/ }))
  expect(post).toHaveBeenCalledTimes(1)
  await act(async () => {
    finish({
      data: { success: false, message: 'Invalid username or password' },
    })
    await response
  })
  await waitFor(() => expect(screen.getByLabelText('Account')).toBeEnabled())
  expect(
    screen.getByRole('link', { name: 'Go to API Platform sign-in' })
  ).toBeVisible()
})
