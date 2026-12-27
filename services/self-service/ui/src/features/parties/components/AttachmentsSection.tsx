import React from 'react';
import { Paperclip, Download } from 'lucide-react';
import type { Attachment } from '../types';
import { safeHref } from '../../../lib/claims';
import { buttonClassName } from '../../../components/button/buttonClassName';
import { DetailSection } from '../../../components/DetailSection/DetailSection';

interface AttachmentsSectionProps {
    attachments?: Attachment[];
}

export const AttachmentsSection: React.FC<AttachmentsSectionProps> = ({ attachments }) => {
    const items = attachments ?? [];
    return (
        <DetailSection title="Attachments" count={items.length} emptyText="No attachments">
            <ul className="detail-list">
                {items.map((att) => {
                    const link = att.url || (att.refType === 'S3' ? att.refId : '');
                    return (
                    <li key={att.id} className="detail-item-row">
                        <Paperclip size={18} className="text-muted" />
                        <div className="detail-content">
                            <span className="detail-label">{att.name}</span>
                            <span className="detail-subtext">{att.attachmentType} • {att.mimeType}</span>
                        </div>
                        {link && (safeHref(link) ? (
                            <a href={safeHref(link)} target="_blank" rel="noopener noreferrer" className={buttonClassName({ variant: 'icon' })} aria-label={`Download ${att.name}`}>
                                <Download size={16} aria-hidden="true" />
                            </a>
                        ) : (
                            <span className="detail-subtext">{link}</span>
                        ))}
                    </li>
                    );
                })}
            </ul>
        </DetailSection>
    );
};
