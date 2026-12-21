import { useState } from 'react';
import { Tag, X, Plus, Search, Link as LinkIcon, Unlink } from 'lucide-react';
import { useCategories } from '../api';
import type { Category } from '../types';
import { IconButton } from '../../../design-system/components/common/IconButton';
import './CategoryPicker.css';
import { StatusBadge } from '../../../components/StatusBadge/StatusBadge';

interface CategoryPickerProps {
    selectedIds: string[];
    onChange: (ids: string[]) => void;
    catalogId?: string;
    variant?: 'tags' | 'list';
    categories?: Category[];
}

export default function CategoryPicker({
    selectedIds,
    onChange,
    catalogId,
    variant = 'tags',
    categories: providedCategories
}: CategoryPickerProps) {
    const { data: fetchedCategories = [], isLoading } = useCategories();
    // Use provided categories if available, otherwise use fetched ones
    const allCategories = providedCategories || fetchedCategories;

    const [isSelecting, setIsSelecting] = useState(false);
    const [searchTerm, setSearchTerm] = useState('');

    const filteredCategories = catalogId
        ? allCategories.filter(c => c.catalogId === catalogId)
        : allCategories;

    const selectedCategories = allCategories.filter(c => selectedIds.includes(c.id));
    const availableCategories = filteredCategories
        .filter(c => !selectedIds.includes(c.id))
        .filter(c => c.name.toLowerCase().includes(searchTerm.toLowerCase()));

    const handleSelect = (id: string) => {
        onChange([...selectedIds, id]);
        setIsSelecting(false);
        setSearchTerm('');
    };

    const handleRemove = (id: string) => {
        onChange(selectedIds.filter(i => i !== id));
    };

    if (variant === 'list') {
        return (
            <div className="category-picker-list">
                <div className="section-header">
                    <h3 className="m-0">Categories</h3>
                    {!isSelecting ? (
                        <button
                            type="button"
                            className="btn btn-secondary btn--sm"
                            onClick={() => setIsSelecting(true)}
                            disabled={isLoading}
                        >
                            <LinkIcon size={16} />
                            <span>Link Category</span>
                        </button>
                    ) : (
                        <button type="button" className="btn btn-secondary btn--sm" onClick={() => setIsSelecting(false)}>
                            <X size={16} />
                            <span>Cancel</span>
                        </button>
                    )}
                </div>

                {isSelecting && (
                    <div className="picker-dropdown" style={{ marginBottom: '1rem' }}>
                        <div className="input-group">
                            <span className="input-group-text">
                                <Search size={16} />
                            </span>
                            <input
                                type="text"
                                className="form-control"
                                placeholder="Search categories..."
                                value={searchTerm}
                                onChange={e => setSearchTerm(e.target.value)}
                                autoFocus
                            />
                        </div>
                        <div className="picker-list" style={{ maxHeight: '200px', overflowY: 'auto' }}>
                            {availableCategories.length === 0 ? (
                                <div className="p-2 text-muted" style={{ textAlign: 'center' }}>No available categories found</div>
                            ) : (
                                availableCategories.map(cat => (
                                    <button
                                        key={cat.id}
                                        type="button"
                                        className="picker-item"
                                        style={{ flexDirection: 'row', justifyContent: 'space-between', alignItems: 'center' }}
                                        onClick={() => handleSelect(cat.id)}
                                    >
                                        <span>{cat.name}</span>
                                        {cat.catalogId && <small className="text-muted">Currently in another catalog</small>}
                                    </button>
                                ))
                            )}
                        </div>
                    </div>
                )}

                <div className="category-list">
                    {selectedCategories.length === 0 ? (
                        <div className="category-list-empty">
                            <p className="text-muted m-0" style={{ fontStyle: 'italic' }}>No categories linked.</p>
                        </div>
                    ) : (
                        selectedCategories.map(cat => (
                            <div key={cat.id} className="category-list-item">
                                <div className="category-name">
                                    <strong>{cat.name}</strong>
                                </div>
                                <div className="category-status">
                                    <StatusBadge status={cat.lifecycleStatus} />
                                </div>
                                <div className="category-actions">
                                    <IconButton
                                        icon={<Unlink size={16} />}
                                        variant="danger"
                                        size="sm"
                                        onClick={() => handleRemove(cat.id)}
                                        title="Unlink Category"
                                        aria-label={`Unlink category ${cat.name}`}
                                    />
                                </div>
                            </div>
                        ))
                    )}
                </div>
            </div>
        );
    }

    return (
        <div className="category-picker">
            <div className="selected-categories">
                {selectedCategories.map(cat => (
                    <span key={cat.id} className="category-tag">
                        <Tag size={14} />
                        {cat.name}
                        <button type="button" onClick={() => handleRemove(cat.id)} aria-label={`Remove ${cat.name}`}>
                            <X size={14} />
                        </button>
                    </span>
                ))}
                {!isSelecting && !isLoading && (
                    <button type="button" className="btn-secondary" onClick={() => setIsSelecting(true)}>
                        <Plus size={14} />
                        <span>Add to Category</span>
                    </button>
                )}
            </div>

            {isSelecting && (
                <div className="picker-dropdown">
                    <div className="picker-header">
                        <h3>Select Category</h3>
                        <button type="button" className="btn-icon btn-sm" onClick={() => setIsSelecting(false)} aria-label="Close category picker">
                            <X size={16} aria-hidden="true" />
                        </button>
                    </div>
                    <div className="picker-search p-2 border-bottom">
                        <input
                            type="text"
                            placeholder="Search categories..."
                            className="form-control"
                            value={searchTerm}
                            onChange={(e) => setSearchTerm(e.target.value)}
                            autoFocus
                        />
                    </div>
                    {availableCategories.length === 0 ? (
                        <p className="p-3 text-muted">No additional categories available.</p>
                    ) : (
                        <div className="picker-list">
                            {availableCategories.map(cat => (
                                <button
                                    key={cat.id}
                                    type="button"
                                    className="picker-item"
                                    onClick={() => handleSelect(cat.id)}
                                >
                                    <strong>{cat.name}</strong>
                                    {cat.catalogId && <span className="text-muted ml-2" style={{ fontSize: '0.75rem' }}>in {cat.catalogId}</span>}
                                </button>
                            ))}
                        </div>
                    )}
                </div>
            )}
        </div>
    );
}
