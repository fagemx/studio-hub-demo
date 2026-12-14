/** @type {import('tailwindcss').Config} */
export default {
  content: ['./index.html', './src/**/*.{ts,tsx}'],
  theme: {
    extend: {
      colors: {
        obsidian: {
          950: '#0b0d12',
          900: '#10131c',
          850: '#131620',
          800: '#191d2b',
          750: '#202638',
        },
      },
      fontFamily: {
        sans: [
          'Inter',
          '"Noto Sans TC"',
          '"PingFang TC"',
          '"Microsoft JhengHei"',
          'system-ui',
          'sans-serif',
        ],
        mono: [
          '"JetBrains Mono"',
          'ui-monospace',
          'SFMono-Regular',
          'Menlo',
          'Consolas',
          'monospace',
        ],
      },
      boxShadow: {
        studio: '0 20px 50px -24px rgba(0, 0, 0, 0.75)',
        'glow-emerald': '0 0 28px -8px rgba(16, 185, 129, 0.45)',
        'glow-amber': '0 0 28px -8px rgba(245, 158, 11, 0.4)',
      },
    },
  },
  plugins: [],
};
