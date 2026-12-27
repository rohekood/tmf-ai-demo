import { Plus, Trash2 } from 'lucide-react';
import type { RelatedParty } from '../types';
import PartyPicker from '../../parties/components/PartyPicker';
import { getPartyDisplayName } from '../../parties/types';
import { FormField } from '../../../components/form/FormField';
import { Button } from '../../../components/button/Button';

interface RelatedPartiesFormProps {
    items: Partial<RelatedParty>[];
    onChange: (items: Partial<RelatedParty>[]) => void;
}

export default function RelatedPartiesForm({ items, onChange }: RelatedPartiesFormProps) {
    const add = () => {
        onChange([...items, { relatedPartyId: '', role: '', name: '' }]);
    };

    const remove = (index: number) => {
        onChange(items.filter((_, i) => i !== index));
    };

    const update = (index: number, field: keyof RelatedParty, value: string) => {
        const updated = [...items];
        updated[index] = { ...updated[index], [field]: value };
        onChange(updated);
    };

    return (
        <div className="card form-section">
            <div className="section-header">
                <h3>Related Parties</h3>
                <Button variant="secondary" size="sm" onClick={add}>
                    <Plus size={16} />
                    <span>Add Party</span>
                </Button>
            </div>

            {items.length === 0 ? (
                <p className="empty-text">No related parties added</p>
            ) : (
                <div className="repeatable-list">
                    {items.map((item, index) => (
                        <div key={index} className="repeatable-item">
                            <div className="form-grid">
                                <div className="form-field form-field--full">
                                    <label id={`rp-party-label-${index}`}>Party</label>
                                    <div role="group" aria-labelledby={`rp-party-label-${index}`}>
                                        <PartyPicker
                                            value={item.relatedPartyId ? {
                                                id: item.relatedPartyId,
                                                name: item.name
                                            } : null}
                                            onChange={(party) => {
                                                const updated = [...items];
                                                if (party) {
                                                    updated[index] = {
                                                        ...updated[index],
                                                        relatedPartyId: party.id,
                                                        name: getPartyDisplayName(party)
                                                    };
                                                } else {
                                                    updated[index] = { ...updated[index], relatedPartyId: '', name: '' };
                                                }
                                                onChange(updated);
                                            }}
                                            placeholder="Select related party..."
                                        />
                                    </div>
                                </div>

                                <FormField label="Role" htmlFor={`rp-role-${index}`}>
                                    <input
                                        id={`rp-role-${index}`}
                                        type="text"
                                        value={item.role}
                                        onChange={(e) => update(index, 'role', e.target.value)}
                                        placeholder="e.g. Parent, Partner"
                                        required
                                    />
                                </FormField>

                                <div className="form-grid__action">
                                    <Button
                                        variant="icon-danger"
                                        onClick={() => remove(index)}
                                        aria-label={`Remove related party ${index + 1}`}
                                    >
                                        <Trash2 size={16} />
                                    </Button>
                                </div>
                            </div>
                        </div>
                    ))}
                </div>
            )}
        </div>
    );
}
