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

    it.each([
        ['online', 'API connection online'],
        ['offline', 'API connection offline'],
        ['checking', 'Checking API connection'],
    ] as const)('%s has the tooltip "%s"', (state, title) => {
        render(<ApiStatus state={state} collapsed={false} />)
        expect(screen.getByRole('status')).toHaveAttribute('title', title)
    })

    it('shows the text and left-aligns the row when expanded', () => {
        render(<ApiStatus state="online" collapsed={false} />)
        expect(screen.getByText('API online')).toHaveClass('sidebar-status-text')
        expect(screen.getByText('API online')).not.toHaveClass('sr-only')
        expect(screen.getByRole('status')).not.toHaveClass('sidebar-status--center')
    })

    it('hides the text visually, keeps it for assistive tech and centres the dot when collapsed', () => {
        render(<ApiStatus state="online" collapsed />)
        expect(screen.getByText('API online')).toHaveClass('sr-only')
        expect(screen.getByText('API online')).not.toHaveClass('sidebar-status-text')
        expect(screen.getByRole('status')).toHaveClass('sidebar-status--center')
    })
})
