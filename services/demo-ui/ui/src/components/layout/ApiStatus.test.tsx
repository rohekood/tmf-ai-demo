import { render, screen } from '@testing-library/react'
import { describe, expect, it } from 'vitest'
import { ApiStatus } from './ApiStatus'

describe('ApiStatus', () => {
    it.each([
        ['online', 'API online'],
        ['offline', 'API offline'],
        ['checking', 'Checking API'],
    ] as const)('%s shows the text %s and a matching dot', (state, text) => {
        const { container } = render(<ApiStatus state={state} collapsed={false} />)
        expect(screen.getByRole('status')).toHaveTextContent(text)
        expect(container.querySelector(`.sidebar-status-dot--${state}`)).not.toBeNull()
    })

    it('hides the decorative dot from assistive technology', () => {
        const { container } = render(<ApiStatus state="online" collapsed={false} />)
        expect(container.querySelector('.sidebar-status-dot')).toHaveAttribute('aria-hidden', 'true')
    })
})
