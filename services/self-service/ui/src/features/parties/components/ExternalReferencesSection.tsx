import React from 'react';
import { Globe } from 'lucide-react';
import type { ExternalReference } from '../types';
import { DetailSection } from '../../../components/DetailSection/DetailSection';

interface ExternalReferencesSectionProps {
    references?: ExternalReference[];
}

export const ExternalReferencesSection: React.FC<ExternalReferencesSectionProps> = ({ references }) => {
    const items = references ?? [];
    return (
        <DetailSection title="External References" count={items.length} emptyText="No external references">
            <ul className="detail-list">
                {items.map((ref) => (
                    <li key={ref.id} className="detail-item-row">
                        <Globe size={18} className="text-muted" />
                        <div className="detail-content">
                            <span className="detail-label">{ref.externalSystemId}</span>
                            <span className="detail-value">{ref.externalReference}</span>
                        </div>
                    </li>
                ))}
            </ul>
        </DetailSection>
    );
};
