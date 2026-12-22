import React from 'react';
import { FileText } from 'lucide-react';
import type { TaxExemption } from '../types';
import { formatDate } from '../../../lib/format';
import { DetailSection } from '../../../components/DetailSection/DetailSection';

interface TaxExemptionsSectionProps {
    exemptions?: TaxExemption[];
}

export const TaxExemptionsSection: React.FC<TaxExemptionsSectionProps> = ({ exemptions }) => {
    const items = exemptions ?? [];
    return (
        <DetailSection title="Tax Exemptions" count={items.length} emptyText="No tax exemptions">
            <ul className="detail-list">
                {items.map((exemption) => (
                    <li key={exemption.id} className="detail-item-row">
                        <FileText size={18} className="text-muted" />
                        <div className="detail-content">
                            <span className="detail-label">{exemption.issuingJurisdiction}</span>
                            <span className="detail-value">{exemption.certificateNumber}</span>
                            <span className="detail-subtext">
                                {exemption.validFor ? (
                                    <>
                                        Valid: {formatDate(exemption.validFor.startDateTime)}
                                        {exemption.validFor.endDateTime ? ` - ${formatDate(exemption.validFor.endDateTime)}` : ' (Indefinite)'}
                                    </>
                                ) : (
                                    <span className="text-muted">No validity period</span>
                                )}
                            </span>
                        </div>
                    </li>
                ))}
            </ul>
        </DetailSection>
    );
};
