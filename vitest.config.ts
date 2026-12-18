import { defineConfig } from 'vitest/config'
import react from '@vitejs/plugin-react'
import path from 'path'

export default defineConfig({
  plugins: [react()],
  test: {
    environment: 'happy-dom',
    globals: true,
    setupFiles: ['vitest.setup.ts'],
    exclude: ['node_modules', 'e2e', '.claude/worktrees'],
    // Node 25+ ships its own global localStorage/sessionStorage, which
    // shadows happy-dom's and cannot be spied on, so storage-failure tests
    // silently stop failing storage. Keep the DOM's Storage on every Node.
    execArgv: ['--no-experimental-webstorage'],
    testTimeout: 30000,
    hookTimeout: 30000,
    server: {
      // The client build aliased below is browser code: it imports
      // `next/router` extensionless, which Node's ESM resolver rejects.
      // Inlining routes it through Vite's resolver, the same one the Next
      // bundler stands in for at runtime.
      deps: { inline: [/@sentry\/nextjs/] },
    },
    coverage: {
      provider: 'v8',
      reporter: ['text', 'json', 'html', 'lcov'],
      // Allow-list, not a deny-list. A deny-list silently shrinks the
      // measured surface every time a directory is added; this list says
      // exactly which code the headline number describes.
      //
      // components/ui/** is the first opted-in component slice. The rest of
      // app/ and components/ (~120k lines of React) stays out on purpose:
      // opting it all in at once buys a percentage by way of mock-heavy
      // tests that assert implementation details. Slices get added as real
      // tests land behind them.
      //
      // Globs are matched against the path relative to the project root, so
      // `hooks/**` and `lib/**` cover only the top-level directories. The
      // nested `hooks/` and `lib/` helpers under app/ and components/ (for
      // example components/features/*/hooks) are listed on purpose: they are
      // plain logic modules. Only their .ts files count, which keeps JSX
      // screens such as the Settings > Hooks page out.
      include: [
        'lib/**/*.{ts,tsx}',
        'hooks/**/*.{ts,tsx}',
        '{app,components}/**/hooks/**/*.ts',
        '{app,components}/**/lib/**/*.ts',
        'app/api/**/*.{ts,tsx}',
        'stores/**/*.{ts,tsx}',
        'components/ui/**/*.{ts,tsx}',
      ],
      exclude: [
        '**/*.d.ts',
        '**/*.config.*',
        '**/mockData/**',
        '**/__tests__/**',
        '**/*.test.{ts,tsx}',
        'lib/logger.ts', // Infrastructure - tested via integration
        'lib/rate-limit.ts', // Infrastructure - tested via integration
        'lib/api/validation.ts', // Middleware - tested via API route tests
        '**/index.ts', // Barrel files
      ],
      // Thresholds are set from a measured run and enforced in CI: the
      // frontend-test job merges every shard with the base configuration,
      // including these global thresholds, and Vitest exits non-zero when
      // any of these is not met. They sit just under the current numbers
      // so the gate starts green and ratchets upward as coverage lands.
      //
      // Measured on this include set (2026-07-20). Local and CI do NOT agree:
      //   local  statements 68.61  branches 61.40  functions 70.40  lines 69.83
      //   CI     statements 67.46  branches 61.40  functions 70.20  lines 68.48
      // Branches and functions match; statements and lines run ~1.2pp lower on
      // the CI runner. The gate is set from the CI numbers with roughly a point
      // of headroom, because CI is the thing that actually blocks a merge —
      // thresholds derived from a local run fail on the first PR that uses them
      // (which is exactly what happened here). Raise these only after checking
      // a CI run, never a local one.
      thresholds: {
        lines: 67,
        functions: 69,
        branches: 60,
        statements: 66,
      },
    },
  },
  resolve: {
    alias: {
      '@': path.resolve(__dirname, ''),
      // The suite runs under happy-dom, so a component importing
      // `@sentry/nextjs` must get the same client build the browser bundle
      // gets; the package.json "browser" condition names this exact entry.
      // Node resolution would hand it `index.server.js` instead. In 10.72
      // and 10.73 that entry could not even load under happy-dom: its vendored
      // webpack plugin branched on `typeof document`, resolved its loader
      // against `document.baseURI` and fed the http: URL to `fileURLToPath`
      // ("The URL must be of scheme file"), killing twelve suites at import
      // (#2444, #2235). Upstream fixed that in 10.74.0
      // (getsentry/sentry-javascript#23789); the alias stays because the
      // browser build is the right one here regardless.
      '@sentry/nextjs': path.resolve(
        __dirname,
        'node_modules/@sentry/nextjs/build/esm/index.client.js',
      ),
    },
  },
})
