import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';

const API_TARGET = 'http://127.0.0.1:18080';

export default defineConfig({
  plugins: [react()],
  server: {
    host: '127.0.0.1',
    port: 15173,
    strictPort: true,
    proxy: {
      '/api': {
        target: API_TARGET,
        changeOrigin: false,
        ws: false,
        timeout: 0,
        proxyTimeout: 0,
        configure: (proxy) => {
          proxy.on('proxyReq', (proxyReq, req) => {
            if (req.url?.includes('/events/stream')) {
              // Prevent upstream compression buffering so SSE chunks flush immediately.
              proxyReq.removeHeader('accept-encoding');
              proxyReq.setHeader('accept', 'text/event-stream');
              proxyReq.setHeader('cache-control', 'no-cache');
            }
          });
          proxy.on('proxyRes', (proxyRes, req) => {
            if (req.url?.includes('/events/stream')) {
              proxyRes.headers['x-accel-buffering'] = 'no';
              proxyRes.headers['cache-control'] = 'no-store';
            }
          });
        },
      },
      '/healthz': {
        target: API_TARGET,
        changeOrigin: false,
        ws: false,
      },
    },
  },
  preview: {
    host: '127.0.0.1',
    port: 15173,
    strictPort: true,
  },
});
