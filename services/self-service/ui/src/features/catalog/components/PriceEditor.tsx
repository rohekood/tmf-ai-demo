import { Plus, Trash2, DollarSign } from 'lucide-react';
import type { ProductOfferingPrice } from '../types';
import { IconButton } from '../../../design-system/components/common/IconButton';
import { FormField } from '../../../components/form/FormField';
import { Button } from '../../../components/button/Button';

interface PriceEditorProps {
    prices: ProductOfferingPrice[];
    onChange: (prices: ProductOfferingPrice[]) => void;
}

export default function PriceEditor({ prices, onChange }: PriceEditorProps) {
    const handleAdd = () => {
        onChange([
            ...prices,
            {
                priceType: 'one_time',
                price: { unit: 'EUR', value: 0 },
            }
        ]);
    };

    const handleRemove = (index: number) => {
        onChange(prices.filter((_, i) => i !== index));
    };

    const handleChange = (index: number, updated: ProductOfferingPrice) => {
        const newPrices = [...prices];
        newPrices[index] = updated;
        onChange(newPrices);
    };

    // A blank category removes the tax list, so the price is taxed at Pricing's default rate.
    const handleTaxCategory = (index: number, p: ProductOfferingPrice, value: string) => {
        const updated: ProductOfferingPrice = { ...p, tax: [{ taxCategory: value }] };
        if (value.trim() === '') delete updated.tax;
        handleChange(index, updated);
    };

    return (
        <div className="card form-section">
            <div className="section-header">
                <h2>Pricing</h2>
                <Button variant="secondary" size="sm" onClick={handleAdd}>
                    <Plus size={16} />
                    <span>Add Price</span>
                </Button>
            </div>

            {prices.length === 0 ? (
                <p className="empty-text">No pricing defined for this offering.</p>
            ) : (
                <div className="repeatable-list">
                    {prices.map((p, index) => (
                        <div key={index} className="repeatable-item">
                            <div className="form-grid form-grid--price">
                                <FormField label="Type" htmlFor={`price-type-${index}`}>
                                    <select
                                        id={`price-type-${index}`}
                                        value={p.priceType}
                                        onChange={(e) => handleChange(index, { ...p, priceType: e.target.value as 'recurring' | 'one_time' | 'usage' })}
                                    >
                                        <option value="one_time">One Time</option>
                                        <option value="recurring">Recurring</option>
                                        <option value="usage">Usage</option>
                                    </select>
                                </FormField>
                                <div className="form-field">
                                    <label htmlFor={`price-amount-${index}`}>Amount</label>
                                    <div className="input-with-icon">
                                        <DollarSign size={16} className="input-icon" />
                                        <input
                                            id={`price-amount-${index}`}
                                            type="number"
                                            value={p.price.value}
                                            onChange={(e) => handleChange(index, { ...p, price: { ...p.price, value: parseFloat(e.target.value) || 0 } })}
                                            placeholder="0.00"
                                        />
                                    </div>
                                </div>
                                <FormField label="Currency" htmlFor={`price-currency-${index}`}>
                                    <input
                                        id={`price-currency-${index}`}
                                        type="text"
                                        value={p.price.unit}
                                        onChange={(e) => handleChange(index, { ...p, price: { ...p.price, unit: e.target.value } })}
                                        placeholder="EUR"
                                    />
                                </FormField>
                                <div className="form-grid__action">
                                    <IconButton
                                        variant="danger"
                                        size="sm"
                                        onClick={() => handleRemove(index)}
                                        icon={<Trash2 size={16} />}
                                        aria-label={`Remove price ${index + 1}`}
                                    />
                                </div>
                            </div>
                            <FormField label="Tax category (blank = default VAT rate)" htmlFor={`price-tax-${index}`} className="mt-2">
                                <input
                                    id={`price-tax-${index}`}
                                    type="text"
                                    maxLength={64}
                                    value={p.tax?.[0]?.taxCategory ?? ''}
                                    onChange={(e) => handleTaxCategory(index, p, e.target.value)}
                                    placeholder="reduced"
                                />
                            </FormField>
                            {p.priceType === 'recurring' && (
                                <FormField label="Unit of Measure (e.g., month, year)" htmlFor={`price-uom-${index}`} className="mt-2">
                                    <input
                                        id={`price-uom-${index}`}
                                        type="text"
                                        value={p.unitOfMeasure || ''}
                                        onChange={(e) => handleChange(index, { ...p, unitOfMeasure: e.target.value })}
                                        placeholder="month"
                                    />
                                </FormField>
                            )}
                        </div>
                    ))}
                </div>
            )}
        </div>
    );
}
