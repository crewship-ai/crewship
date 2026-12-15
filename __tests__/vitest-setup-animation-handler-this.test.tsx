import { describe, it, expect } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import { AnimatePresence, motion } from 'motion/react'

/**
 * Guards the Animation event-handler binding in vitest.setup.ts.
 *
 * A handler property such as `onfinish` runs with `this` set to the Animation,
 * as in a browser. motion 15 finishes its pooled WAAPI animations through
 * `onfinish` and reads `this.track`; without the binding happy-dom throws there
 * and an `AnimatePresence mode="wait"` never shows the next view.
 */
describe('Animation event handlers under happy-dom', () => {
  it('runs onfinish with this set to the animation, and returns what was assigned', async () => {
    const animation = new Animation(new KeyframeEffect(document.createElement('div'), [{ opacity: 0 }, { opacity: 1 }], 1))
    let receiver: unknown
    function handler(this: Animation) { receiver = this }
    animation.onfinish = handler
    expect(animation.onfinish).toBe(handler)
    animation.finish()
    await waitFor(() => expect(receiver).toBe(animation))
  })

  it('lets AnimatePresence mode="wait" mount the next view after an exit', async () => {
    const view = (key: string) => (
      <AnimatePresence mode="wait">
        <motion.div
          key={key}
          data-testid={key}
          initial={{ opacity: 0, x: 24 }}
          animate={{ opacity: 1, x: 0 }}
          exit={{ opacity: 0, x: -24 }}
          transition={{ duration: 0.05 }}
        />
      </AnimatePresence>
    )
    const { rerender } = render(view('first'))
    expect(screen.getByTestId('first')).toBeInTheDocument()
    rerender(view('second'))
    await waitFor(() => expect(screen.getByTestId('second')).toBeInTheDocument())
    expect(screen.queryByTestId('first')).not.toBeInTheDocument()
  })
})
