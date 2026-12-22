import { Plus, Trash2 } from 'lucide-react';
import type { ProductSpecCharacteristic } from '../types';
import { FormField } from '../../../components/form/FormField';

interface CharacteristicEditorProps {
    characteristics: Record<string, ProductSpecCharacteristic>;
    onChange: (characteristics: Record<string, ProductSpecCharacteristic>) => void;
}

export default function CharacteristicEditor({ characteristics, onChange }: CharacteristicEditorProps) {
    const handleAdd = () => {
        const name = `New Characteristic ${Object.keys(characteristics).length + 1}`;
        onChange({
            ...characteristics,
            [name]: {
                name,
                valueType: 'string',
                configurable: true,
            },
        });
    };

    const handleRemove = (name: string) => {
        const updated = { ...characteristics };
        delete updated[name];
        onChange(updated);
    };

    const handleChange = (oldName: string, updated: ProductSpecCharacteristic) => {
        const newCharacteristics = { ...characteristics };
        if (oldName !== updated.name) {
            delete newCharacteristics[oldName];
        }
        newCharacteristics[updated.name] = updated;
        onChange(newCharacteristics);
    };

    return (
        <div className="card form-section">
            <div className="section-header">
                <h2>Characteristics</h2>
                <button type="button" className="btn btn-secondary btn-sm" onClick={handleAdd}>
                    <Plus size={16} />
                    <span>Add Characteristic</span>
                </button>
            </div>

            {Object.keys(characteristics).length === 0 ? (
                <p className="empty-text">No characteristics defined.</p>
            ) : (
                <div className="repeatable-list">
                    {Object.entries(characteristics).map(([name, char], index) => (
                        <div key={name} className="repeatable-item">
                            <div className="form-grid" style={{ gridTemplateColumns: '1fr 1fr 120px auto', gap: '1rem' }}>
                                <FormField label="Name" htmlFor={`characteristic-name-${index}`}>
                                    <input
                                        id={`characteristic-name-${index}`}
                                        type="text"
                                        value={char.name}
                                        onChange={(e) => handleChange(name, { ...char, name: e.target.value })}
                                        required
                                    />
                                </FormField>
                                <FormField label="Value Type" htmlFor={`characteristic-type-${index}`}>
                                    <select
                                        id={`characteristic-type-${index}`}
                                        value={char.valueType}
                                        onChange={(e) => handleChange(name, { ...char, valueType: e.target.value as 'string' | 'number' | 'boolean' })}
                                    >
                                        <option value="string">String</option>
                                        <option value="number">Number</option>
                                        <option value="boolean">Boolean</option>
                                    </select>
                                </FormField>
                                <div className="form-field" style={{ display: 'flex', flexDirection: 'column', justifyContent: 'center' }}>
                                    <label className="checkbox-label">
                                        <input
                                            type="checkbox"
                                            checked={char.configurable}
                                            onChange={(e) => handleChange(name, { ...char, configurable: e.target.checked })}
                                        />
                                        <span>Configurable</span>
                                    </label>
                                </div>
                                <div className="form-grid__action">
                                    <button
                                        type="button"
                                        className="btn-icon btn-icon--danger"
                                        onClick={() => handleRemove(name)}
                                        aria-label={`Remove characteristic ${name}`}
                                    >
                                        <Trash2 size={16} aria-hidden="true" />
                                    </button>
                                </div>
                            </div>
                            <FormField label="Description (Optional)" htmlFor={`characteristic-description-${index}`} className="mt-2">
                                <input
                                    id={`characteristic-description-${index}`}
                                    type="text"
                                    value={char.description || ''}
                                    placeholder="Briefly describe this characteristic..."
                                    onChange={(e) => handleChange(name, { ...char, description: e.target.value })}
                                />
                            </FormField>
                        </div>
                    ))}
                </div>
            )}
        </div>
    );
}
