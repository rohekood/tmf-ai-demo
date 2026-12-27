import React from 'react';
import { FormField } from '../../components/form/FormField';
import { Button } from '../../components/button/Button';

export interface AddressFormData {
    street: string;
    number: string;
    city: string;
    zip: string;
}

interface AddressFormProps {
    address: AddressFormData;
    onChange: (address: AddressFormData) => void;
    onSubmit: (e: React.FormEvent) => void;
    isPending: boolean;
}

export function AddressForm({ address, onChange, onSubmit, isPending }: AddressFormProps) {
    return (
        <form onSubmit={onSubmit} className="form">
            <div className="form-grid">
                <FormField label="Street" htmlFor="address-street">
                    <input
                        id="address-street"
                        type="text"
                        value={address.street}
                        onChange={(e) => onChange({ ...address, street: e.target.value })}
                        required
                    />
                </FormField>
                <FormField label="Number" htmlFor="address-number">
                    <input
                        id="address-number"
                        type="text"
                        value={address.number}
                        onChange={(e) => onChange({ ...address, number: e.target.value })}
                        required
                    />
                </FormField>
                <FormField label="City" htmlFor="address-city">
                    <input
                        id="address-city"
                        type="text"
                        value={address.city}
                        onChange={(e) => onChange({ ...address, city: e.target.value })}
                        required
                    />
                </FormField>
                <FormField label="ZIP" htmlFor="address-zip">
                    <input
                        id="address-zip"
                        type="text"
                        value={address.zip}
                        onChange={(e) => onChange({ ...address, zip: e.target.value })}
                        required
                    />
                </FormField>
            </div>
            <Button variant="primary" type="submit" disabled={isPending}>
                {isPending ? 'Checking...' : 'Check Availability'}
            </Button>
        </form>
    );
}
