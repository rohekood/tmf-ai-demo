import { useMemo, useState } from 'react';
import { createColumnHelper, getCoreRowModel } from '@tanstack/react-table';
import { Package } from 'lucide-react';
import { PageHeader } from '../../components/PageHeader/PageHeader';
import { DataTable } from '../../components/list/DataTable';
import { EmptyState } from '../../components/state/EmptyState';
import { StatusBadge } from '../../components/StatusBadge/StatusBadge';
import { Button, ButtonLink } from '../../components/button/Button';
import { useReactTable } from '../../hooks/useReactTable';
import { formatDate } from '../../lib/format';
import { useOfferings } from '../catalog/api';
import { useMyProducts, isRouteOff, PRODUCTS_PAGE_SIZE } from './api';
import type { Product } from './types';
import './MyProductsPage.css';

const columnHelper = createColumnHelper<Product>();

/** The bought quantity; Product Inventory records it as the `quantity` characteristic. */
const quantityOf = (p: Product): string => {
    const value = p.productCharacteristic?.find((c) => c.name === 'quantity')?.value;
    return value === undefined ? '' : String(value);
};

export default function MyProductsPage() {
    const [offset, setOffset] = useState(0);
    const { data, isLoading, error, refetch } = useMyProducts({ offset, limit: PRODUCTS_PAGE_SIZE });
    // The catalog query is only a name lookup: if it fails or is slow the page shows offering ids.
    const { data: offerings } = useOfferings();

    const names = useMemo(() => new Map((offerings ?? []).map((o) => [o.id, o.name])), [offerings]);
    const products = useMemo(() => data?.items ?? [], [data]);
    const total = data?.total;
    // Exact when the service reports the total; otherwise a full page is the only "more" signal.
    const hasNext = total === undefined ? products.length === PRODUCTS_PAGE_SIZE : offset + products.length < total;
    const unavailable = isRouteOff(error);

    const columns = useMemo(
        () => [
            columnHelper.display({
                id: 'offering',
                header: 'Offering',
                cell: (info) => {
                    const id = info.row.original.productOffering?.id;
                    if (!id) return <span className="my-products-muted">Unknown offering</span>;
                    const name = names.get(id);
                    return (
                        <div className="my-products-offering">
                            <span className="my-products-name">{name ?? id}</span>
                            {name && <span className="my-products-id">{id}</span>}
                        </div>
                    );
                },
            }),
            columnHelper.display({ id: 'quantity', header: 'Quantity', cell: (info) => quantityOf(info.row.original), size: 100 }),
            columnHelper.accessor('status', { header: 'Status', cell: (info) => <StatusBadge status={info.getValue()} />, size: 120 }),
            columnHelper.accessor('creationDate', { header: 'Created', cell: (info) => formatDate(info.getValue(), '-'), size: 140 }),
        ],
        [names],
    );

    const table = useReactTable({ data: products, columns, getCoreRowModel: getCoreRowModel() });

    return (
        <div className="my-products-page">
            <PageHeader title="My products" subtitle="The products you own, created when your orders complete" />
            <DataTable
                table={table}
                isLoading={isLoading}
                error={unavailable ? null : error}
                onRetry={() => void refetch()}
                subject="products"
                empty={
                    unavailable ? (
                        <EmptyState
                            icon={<Package size={48} />}
                            title="My products is not available yet."
                            description="Your products cannot be shown until product inventory is switched on for this environment."
                        />
                    ) : offset > 0 ? (
                        <EmptyState
                            icon={<Package size={48} />}
                            title="No more products."
                            action={<Button variant="secondary" onClick={() => setOffset(0)}>Back to the first page</Button>}
                        />
                    ) : (
                        <EmptyState
                            icon={<Package size={48} />}
                            title="You don't have any products yet."
                            description="Products appear here once an order you placed completes."
                            action={<ButtonLink variant="primary" to="/order/qualify">Check availability</ButtonLink>}
                        />
                    )
                }
            />
            {(offset > 0 || hasNext) && !isLoading && !error && (
                <nav className="my-products-paging" aria-label="Products pages">
                    <Button variant="secondary" disabled={offset === 0} onClick={() => setOffset(Math.max(0, offset - PRODUCTS_PAGE_SIZE))}>
                        Previous
                    </Button>
                    <span className="my-products-muted">
                        Page {offset / PRODUCTS_PAGE_SIZE + 1}
                        {total !== undefined && ` of ${Math.max(1, Math.ceil(total / PRODUCTS_PAGE_SIZE))} (${total} in total)`}
                    </span>
                    <Button variant="secondary" disabled={!hasNext} onClick={() => setOffset(offset + PRODUCTS_PAGE_SIZE)}>
                        Next
                    </Button>
                </nav>
            )}
        </div>
    );
}
