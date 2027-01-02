import { expect, afterEach, vi } from 'vitest'
import { cleanup, configure } from '@testing-library/react'
import * as matchers from '@testing-library/jest-dom/matchers'
import { supportsFlags } from 'motion'

// findBy*/waitFor ceiling. The 1 s default timed out unrelated tests under
// full parallel load (lib/__tests__/testing-library-wait.test.ts).
configure({ asyncUtilTimeout: 3000 })

// Extend Vitest's expect with jest-dom matchers
expect.extend(matchers)

// The suite runs as Chromium, where the Craft editors open. happy-dom has no
// credentialless frames, and without them the app shows its "open this in
// Chrome or Edge" preview instead. A test of that browser deletes the property.
if (typeof HTMLIFrameElement !== 'undefined' && !('credentialless' in HTMLIFrameElement.prototype)) {
  Object.defineProperty(HTMLIFrameElement.prototype, 'credentialless', { configurable: true, writable: true, value: false })
}

// Mock localStorage
const localStorageMock = {
  getItem: vi.fn(() => null),
  setItem: vi.fn(),
  removeItem: vi.fn(),
  clear: vi.fn(),
}
Object.defineProperty(global, 'localStorage', { value: localStorageMock })

// Mock Next.js navigation
vi.mock('next/navigation', () => ({
  useRouter: () => ({
    push: vi.fn(),
    replace: vi.fn(),
    prefetch: vi.fn(),
    back: vi.fn(),
    forward: vi.fn(),
    refresh: vi.fn(),
  }),
  useSearchParams: () => new URLSearchParams(),
  usePathname: () => '/',
}))

// No test may open a socket.
//
// The release-1.0 audit flagged that the suite "attempted connections to
// localhost:3000 during test setup" and asked for it to be classified as an
// intentional fixture dependency or an isolation defect. It was a defect, and
// it stayed invisible for months because it is silent: the connection is
// refused, nothing awaits it, the suite still reports 4308/4308 passing, and
// the only trace is an ECONNREFUSED stack in the noise.
//
// Silent is the problem, not the socket. On a machine where something IS
// listening on :3000, an unmocked call starts succeeding and a test begins
// asserting against whatever answered.
//
// So the default `fetch` records the attempt and rejects by name. A test that
// wants network behaviour stubs `fetch` itself, which overrides this; a test
// that did not mean to make one gets a failure that names the URL instead of
// an ECONNREFUSED nobody attributes.
const unmockedFetches: string[] = []
vi.stubGlobal(
  'fetch',
  vi.fn((input: RequestInfo | URL) => {
    const url =
      typeof input === 'string'
        ? input
        : input instanceof URL
          ? input.href
          : (input as Request).url
    unmockedFetches.push(url)
    return Promise.reject(
      new Error(
        `unmocked network call to ${url} — mock fetch in this test, or stub the ` +
          `module that calls it. See vitest.setup.ts.`,
      ),
    )
  }),
)

// Cleanup after each test
afterEach(() => {
  cleanup()
  vi.clearAllMocks()
  const leaked = unmockedFetches.splice(0)
  if (leaked.length > 0) {
    const unique = [...new Set(leaked)]
    throw new Error(
      `${leaked.length} unmocked network call(s) escaped this test:\n` +
        unique.map((u) => `  - ${u}`).join('\n') +
        `\nA unit test must not depend on a listener. Mock fetch, or stub the module.`,
    )
  }
})

// happy-dom rejects `Animation.finished` on cancel, and creates it eagerly.
//
// Per WAAPI, `cancel()` rejects the animation's finished promise with an
// AbortError — happy-dom 20.12.0 does exactly that. A browser gets away with
// it because the spec builds `finished` lazily, on first access of the getter:
// an animation nobody awaited has no promise to reject, so nothing is ever
// unhandled. happy-dom instead assigns `finished` as an instance field in the
// constructor (and again in `play()`), so every animation carries a live,
// unwatched promise.
//
// motion drives its exit transitions through WAAPI and cancels them on
// unmount — which every `cleanup()` triggers. Its own `cancel()` wraps the
// call in try/catch, but the rejection lands asynchronously on `finished`, so
// the catch never sees it. The result was 1493 unhandled rejections across 11
// test files with 7012 tests passing and zero assertions failing.
//
// Attaching a no-op handler restores the browser's observable behaviour: the
// promise is marked handled, so an animation nobody awaited stays silent. A
// test that does await `finished` is unaffected — `.catch()` derives a new
// promise and leaves the original's rejection visible to every other consumer.
if (typeof globalThis.Animation === 'function') {
  const cancel = globalThis.Animation.prototype.cancel
  globalThis.Animation.prototype.cancel = function (this: Animation) {
    this.finished?.catch(() => {})
    return cancel.call(this)
  }
}

// happy-dom never fires onfinish for a constructed, startTime-driven Animation.
//
// From 14.7 motion groups an element's transform values (x, y, scale, ...)
// into one WAAPI animation it builds as `new Animation(new KeyframeEffect())`,
// starts by setting `startTime`, and completes from `onfinish`. happy-dom
// accepts all of that but never advances or finishes such an animation, so an
// AnimatePresence exit that moves x never completes and the element stays in
// the DOM (#4488, #4763). Real browsers finish it; this is a test-DOM gap.
//
// motion only groups transforms where `linear()` easing is supported, and
// exposes `supportsFlags` for test suites to set those capabilities. Declaring
// no `linear()` support keeps transforms on motion's JS frameloop, as they
// were through 14.6. Guarded by __tests__/vitest-setup-motion-transform.test.tsx.
supportsFlags.linearEasing = false

// happy-dom calls an Animation's `onfinish`/`oncancel`/`onremove` without `this`.
//
// Per the HTML event handler processing algorithm, a handler property is
// invoked with `this` set to the event's currentTarget — the Animation. happy-dom
// 21.0.4 calls it as a bare function. From 15.0 motion pools WAAPI animations and
// finishes them through `native.onfinish = onNativeFinish`, which reads
// `this.track`; in happy-dom that throws, the exit never completes, and an
// `AnimatePresence mode="wait"` never mounts what comes next. Real browsers bind
// `this`; this is a test-DOM gap. Binding the handler on assignment restores the
// spec behaviour, and the getter still returns what was assigned. Guarded by
// __tests__/vitest-setup-animation-handler-this.test.tsx.
if (typeof globalThis.Animation === 'function') {
  for (const name of ['onfinish', 'oncancel', 'onremove'] as const) {
    // The window's Animation subclasses happy-dom's, which owns the accessor.
    let owner: object | null = globalThis.Animation.prototype
    while (owner && !Object.prototype.hasOwnProperty.call(owner, name)) owner = Object.getPrototypeOf(owner)
    const descriptor = owner ? Object.getOwnPropertyDescriptor(owner, name) : undefined
    if (!descriptor?.get || !descriptor.set) continue
    const { get, set } = descriptor
    const assigned = new WeakMap<Animation, unknown>()
    Object.defineProperty(globalThis.Animation.prototype, name, {
      ...descriptor,
      get(this: Animation) {
        return assigned.has(this) ? assigned.get(this) : get.call(this)
      },
      set(this: Animation, value: unknown) {
        assigned.set(this, value)
        set.call(this, typeof value === 'function' ? value.bind(this) : value)
      },
    })
  }
}

// happy-dom's window is 1024 px wide, which Harbor 2 (#3358) treats as a
// tablet: the SecondaryPanel then starts closed and floats (COM-05, #3481).
// Unit tests are written against the desktop layout unless they set a width
// or mock the breakpoint themselves, so the default window is a desktop one.
type HappyDOMApi = { setViewport?: (v: { width: number; height: number }) => void }
const happyDOM = (globalThis as { happyDOM?: HappyDOMApi; window?: { happyDOM?: HappyDOMApi } }).window?.happyDOM ?? (globalThis as { happyDOM?: HappyDOMApi }).happyDOM
happyDOM?.setViewport?.({ width: 1440, height: 900 })
