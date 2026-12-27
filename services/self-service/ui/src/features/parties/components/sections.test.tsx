import { render, screen, fireEvent } from '@testing-library/react'
import { describe, it, expect, vi } from 'vitest'
import { AttachmentsSection } from './AttachmentsSection'
import { ExternalReferencesSection } from './ExternalReferencesSection'
import PartyPicker from './PartyPicker'

vi.mock('../PartySelector', () => ({
    default: ({ selectedPartyId, onSelect }: { selectedPartyId?: string; onSelect: (p: unknown) => void }) => (
        <div>
            <span data-testid="sel">{selectedPartyId ?? 'none'}</span>
            <button onClick={() => onSelect({ id: 'p7', '@type': 'Individual', givenName: 'Ann', familyName: 'Lee' })}>select-ann</button>
        </div>
    ),
}))

describe('AttachmentsSection', () => {
    it('shows an empty state for none or undefined', () => {
        const { rerender } = render(<AttachmentsSection attachments={[]} />)
        expect(screen.getByText('No attachments')).toBeInTheDocument()
        rerender(<AttachmentsSection />)
        expect(screen.getByText('No attachments')).toBeInTheDocument()
        expect(screen.getByText('0')).toBeInTheDocument()
    })
    it('lists attachments and links only those with a url', () => {
        render(<AttachmentsSection attachments={[
            { id: '1', ownerId: 'p', name: 'a.pdf', attachmentType: 'Doc', mimeType: 'application/pdf', refType: 'S3', refId: 'http://x/a.pdf' },
            { id: '2', ownerId: 'p', name: 'b.txt', attachmentType: 'Doc', mimeType: 'text/plain', refType: 'Internal', refId: 'f3b1c2d4' },
        ]} />)
        expect(screen.getByText('a.pdf')).toBeInTheDocument()
        expect(screen.getByText('Doc • application/pdf')).toBeInTheDocument()
        expect(screen.getAllByRole('link')).toHaveLength(1)
        expect(screen.getByRole('link', { name: 'Download a.pdf' })).toHaveAttribute('href', 'http://x/a.pdf')
        expect(screen.getByRole('link')).toHaveAttribute('rel', 'noopener noreferrer')
        expect(screen.getByRole('link')).toHaveAttribute('target', '_blank')
    })
    it('prefers a url over the stored reference', () => {
        render(<AttachmentsSection attachments={[
            { id: '1', ownerId: 'p', name: 'a.pdf', attachmentType: 'Doc', mimeType: 'application/pdf', refType: 'S3', refId: 'http://x/ref', url: 'http://x/url' },
        ]} />)
        expect(screen.getByRole('link')).toHaveAttribute('href', 'http://x/url')
    })
    it('renders an unsafe S3 reference or url as plain text, not a link', () => {
        render(<AttachmentsSection attachments={[
            { id: '1', ownerId: 'p', name: 'evil', attachmentType: 'Doc', mimeType: 'text/html', refType: 'S3', refId: 'javascript:alert(1)' },
            { id: '2', ownerId: 'p', name: 'evil2', attachmentType: 'Doc', mimeType: 'text/html', refType: '', refId: '', url: 'data:text/html,x' },
        ]} />)
        expect(screen.queryByRole('link')).not.toBeInTheDocument()
        expect(screen.getByText('javascript:alert(1)')).toBeInTheDocument()
        expect(screen.getByText('data:text/html,x')).toBeInTheDocument()
    })
})

describe('ExternalReferencesSection', () => {
    it('shows an empty state for none or undefined', () => {
        const { rerender } = render(<ExternalReferencesSection references={[]} />)
        expect(screen.getByText('No external references')).toBeInTheDocument()
        rerender(<ExternalReferencesSection />)
        expect(screen.getByText('No external references')).toBeInTheDocument()
    })
    it('lists references', () => {
        render(<ExternalReferencesSection references={[{ id: '1', partyId: 'p', externalSystemId: 'CRM', externalReference: 'X-42' }]} />)
        expect(screen.getByText('CRM')).toBeInTheDocument()
        expect(screen.getByText('X-42')).toBeInTheDocument()
        expect(screen.getByText('1')).toBeInTheDocument()
    })
})

describe('PartyPicker', () => {
    it('read-only without a value says no party selected and never opens the selector', () => {
        render(<PartyPicker value={null} onChange={() => {}} readOnly />)
        expect(screen.getByText('No party selected')).toBeInTheDocument()
        expect(screen.queryByTestId('sel')).not.toBeInTheDocument()
    })

    it('without a value opens the selector, selects a party and shows its card', () => {
        const onChange = vi.fn()
        const { rerender } = render(<PartyPicker value={null} onChange={onChange} />)
        expect(screen.getByTestId('sel')).toHaveTextContent('none')
        fireEvent.click(screen.getByText('select-ann'))
        expect(onChange).toHaveBeenCalledWith(expect.objectContaining({ id: 'p7' }))
        rerender(<PartyPicker value={{ id: 'p7', '@type': 'Individual', givenName: 'Ann', familyName: 'Lee' } as never} onChange={onChange} />)
        expect(screen.getByText('Ann Lee')).toBeInTheDocument()
        expect(screen.getByText('Individual')).toBeInTheDocument()
    })

    it('Cancel in the selector returns to the empty prompt, which reopens it', () => {
        render(<PartyPicker value={null} onChange={() => {}} placeholder="Pick one" />)
        fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))
        expect(screen.queryByTestId('sel')).not.toBeInTheDocument()
        fireEvent.click(screen.getByRole('button', { name: /Pick one/ }))
        expect(screen.getByTestId('sel')).toBeInTheDocument()
    })

    it('shows a card for a plain id/name value, lets you change it, and falls back to Unknown Party', () => {
        const { rerender } = render(<PartyPicker value={{ id: 'p1', name: 'Acme' }} onChange={() => {}} customActions={<i>extra</i>} />)
        expect(screen.getByText('Acme')).toBeInTheDocument()
        expect(screen.getByText('extra')).toBeInTheDocument()
        expect(screen.queryByText('Type:')).not.toBeInTheDocument()
        fireEvent.click(screen.getByRole('button', { name: 'Change Party' }))
        expect(screen.getByTestId('sel')).toHaveTextContent('p1')
        rerender(<PartyPicker value={{ id: 'p2', name: '' }} onChange={() => {}} readOnly />)
        expect(screen.getByText('Unknown Party')).toBeInTheDocument()
        expect(screen.queryByRole('button', { name: 'Change Party' })).not.toBeInTheDocument()
    })
})
