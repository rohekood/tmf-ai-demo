import { render, screen } from '@testing-library/react'
import { describe, it, expect } from 'vitest'
import { ButtonArea } from './ButtonArea'

describe('ButtonArea', () => {
    it('defaults to end alignment', () => {
        render(<ButtonArea><button>Go</button></ButtonArea>)
        expect(screen.getByRole('button', { name: 'Go' }).parentElement).toHaveClass('button-area', 'button-area--end')
    })
    it('applies alignment and extra class', () => {
        render(<ButtonArea alignment="between" className="extra"><button>Go</button></ButtonArea>)
        expect(screen.getByRole('button').parentElement).toHaveClass('button-area--between', 'extra')
    })
})
