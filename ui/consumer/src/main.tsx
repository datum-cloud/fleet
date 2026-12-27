import MachineDetail from './pages/machine-detail';
import MachineList from './pages/machine-list';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { StrictMode } from 'react';
import { createRoot } from 'react-dom/client';
import { MemoryRouter, Route, Routes } from 'react-router';

const queryClient = new QueryClient();

createRoot(document.getElementById('root')!).render(
  <StrictMode>
    <QueryClientProvider client={queryClient}>
      <div style={{ maxWidth: 960, margin: '2rem auto', padding: '0 1rem', fontFamily: 'system-ui' }}>
        <p style={{ opacity: 0.6 }}>
          Standalone preview. The portal loads this plugin through
          <code> /plugin-manifest.json</code> and <code>/remoteEntry.js</code>, not this page.
          Without the portal proxy the list shows its error state. Run
          <code> pnpm build:fixtures</code> to preview it with synthetic data.
        </p>
        <MemoryRouter initialEntries={['/project/demo-project/services/fleet']}>
          <Routes>
            <Route path="/project/:projectId/services/:serviceSlug" element={<MachineList />} />
            <Route path="/project/:projectId/services/:serviceSlug/:machineName" element={<MachineDetail />} />
          </Routes>
        </MemoryRouter>
      </div>
    </QueryClientProvider>
  </StrictMode>
);
