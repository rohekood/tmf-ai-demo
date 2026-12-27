import { useState, useMemo } from 'react';
import { useConfirm } from '../../components/dialogs/Confirm';
import { useNavigate } from 'react-router-dom';
import { Plus, Eye, Edit, Trash2, ChevronRight, ChevronDown, FolderTree } from 'lucide-react';
import { PageHeader } from '../../components/PageHeader/PageHeader';
import { EmptyState } from '../../components/state/EmptyState';
import { useCategories, useDeleteCategory } from './api';
import type { Category } from './types';
import './CategoryListPage.css';
import { Button, ButtonLink } from '../../components/button/Button';

interface CategoryNode extends Category {
    children: CategoryNode[];
    level: number;
}

export default function CategoryListPage() {
    const navigate = useNavigate();
    const { data: categories = [], isLoading, isError } = useCategories();
    const deleteMutation = useDeleteCategory();
    const confirmAction = useConfirm();
    const [expandedIds, setExpandedIds] = useState<Set<string>>(new Set());

    // Build the tree structure
    const categoryTree = useMemo(() => {
        const buildTree = (parentId: string | undefined, level: number): CategoryNode[] => {
            return categories
                .filter(c => c.parentId === parentId || (!parentId && (!c.parentId || c.isRoot)))
                .map(c => ({
                    ...c,
                    level,
                    children: buildTree(c.id, level + 1)
                }));
        };
        return buildTree(undefined, 0);
    }, [categories]);

    const toggleExpand = (id: string) => {
        setExpandedIds(prev => {
            const next = new Set(prev);
            if (next.has(id)) next.delete(id);
            else next.add(id);
            return next;
        });
    };

    const handleDelete = async (id: string) => {
        const confirmed = await confirmAction({
            title: 'Delete category',
            message: 'Are you sure you want to delete this category?',
            confirmLabel: 'Delete',
            tone: 'danger',
        });
        if (confirmed) {
            await deleteMutation.mutateAsync(id);
        }
    };

    const renderNode = (node: CategoryNode) => {
        const hasChildren = node.children.length > 0;
        const isExpanded = expandedIds.has(node.id);

        return (
            <div key={node.id}>
                <div
                    className="category-item"
                    style={{ paddingLeft: `${node.level * 24 + 16}px` }}
                >
                    <div className="category-info">
                        {hasChildren ? (
                            <button
                                className="btn-icon-toggle"
                                onClick={() => toggleExpand(node.id)}
                                aria-label={isExpanded ? `Collapse ${node.name}` : `Expand ${node.name}`}
                            >
                                {isExpanded ? <ChevronDown size={16} /> : <ChevronRight size={16} />}
                            </button>
                        ) : (
                            <span className="category-toggle-spacer"></span>
                        )}
                        <FolderTree size={18} className="text-muted category-icon-dim" />
                        <div className="category-name">
                            <span>{node.name}</span>
                            {node.description && <span className="category-desc">{node.description}</span>}
                        </div>
                        {node.isRoot && <span className="badge-root">ROOT</span>}
                    </div>

                    <div className="category-actions">
                        <ButtonLink variant="icon-outline" to={`/catalog/categories/${node.id}`} title="View">
                            <Eye size={14} />
                        </ButtonLink>
                        <ButtonLink variant="icon-outline" to={`/catalog/categories/${node.id}/edit`} title="Edit">
                            <Edit size={14} />
                        </ButtonLink>
                        <Button
                            variant="icon-outline-danger"
                            onClick={() => handleDelete(node.id)}
                            disabled={hasChildren}
                            title={hasChildren ? "Remove sub-categories first" : "Delete category"}
                        >
                            <Trash2 size={14} />
                        </Button>
                    </div>
                </div>
                {hasChildren && isExpanded && (
                    <div className="category-children">
                        {node.children.map(renderNode)}
                    </div>
                )}
            </div>
        );
    };

    if (isLoading) return <div className="p-5 text-center">Loading categories...</div>;
    if (isError) return <div className="alert alert-danger" role="alert">Error loading categories.</div>;

    return (
        <div className="category-page">
            <PageHeader
                title="Categories"
                subtitle="Manage product catalog hierarchy"
                actions={
                    <Button variant="primary" onClick={() => navigate('/catalog/categories/new')}>
                        <Plus size={18} className="me-2" />
                        New Category
                    </Button>
                }
            />

            <div className="category-tree-card">
                <div className="category-list">
                    {categoryTree.length === 0 ? (
                        <EmptyState
                            bare
                            icon={<FolderTree size={48} />}
                            title="No categories found."
                            action={
                                <Button variant="primary" onClick={() => navigate('/catalog/categories/new')}>
                                    Create your first category
                                </Button>
                            }
                        />
                    ) : (
                        categoryTree.map(renderNode)
                    )}
                </div>
            </div>
        </div>
    );
}
