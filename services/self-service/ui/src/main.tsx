import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import { RouterProvider } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { router } from './router'
import { holdRequestsUntilAuthReady, onLateAuthReady } from './api/client'
import { AuthTokenSync } from './components/auth/AuthTokenSync'
import { NotificationProvider } from './design-system/components/common/ToastProvider'
import { ConfirmProvider } from './components/dialogs/ConfirmProvider'
import { AuthProvider } from './auth/client'
import { CartAddFailureNotifier } from './features/ordering/CartAddFailureNotifier'
import { getRuntimeConfig } from './config/runtime'
import './index.css'

// The tab title carries the configured product name (index.html holds the neutral default).
document.title = getRuntimeConfig().appName

// Create a client with default options
const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      staleTime: 1000 * 60, // 1 minute
      retry: 1,
    },
  },
})

// Requests wait for AuthTokenSync to resolve the session/token before going out.
holdRequestsUntilAuthReady()
// Requests sent unauthenticated after the readiness timeout may have failed with a 401
// that nothing retries: once the late token arrives, refetch everything.
onLateAuthReady(() => void queryClient.invalidateQueries())

createRoot(document.getElementById('root')!).render(
  <StrictMode>
    <AuthProvider>
      <AuthTokenSync />
      <NotificationProvider>
        <ConfirmProvider>
          <QueryClientProvider client={queryClient}>
            <CartAddFailureNotifier />
            <RouterProvider router={router} />
          </QueryClientProvider>
        </ConfirmProvider>
      </NotificationProvider>
    </AuthProvider>
  </StrictMode>,
)
