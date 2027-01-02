import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { createColumnHelper, getCoreRowModel } from '@tanstack/react-table';
import { Package } from 'lucide-react';
import { PageHeader } from '../../components/PageHeader/PageHeader';
import { DataTable } from '../../components/list/DataTable';
import { EmptyState } from '../../components/state/EmptyState';
import { StatusBadge } from '../../components/StatusBadge/StatusBadge';
import { Button, ButtonLink } from '../../components/button/Button';
import { useReactTable } from '../../hooks/useReactTable';
import { formatDate } from '../../lib/format';
import { useConfirm } from '../../components/dialogs/Confirm';
import { saveErrorMessage } from '../../lib/saveError';
import { useOfferings } from '../catalog/api';
import { RecommendationsSection } from '../recommendations/RecommendationsSection';
import { useMyProducts, useTerminateProduct, isRouteOff, PRODUCTS_PAGE_SIZE, type ProductsPage } from './api';
import type { Product } from './types';
import './MyProductsPage.css';

const columnHelper = createColumnHelper<Product>();

/** The bought quantity; Product Inventory records it as the `quantity` characteristic. */
const quantityOf = (p: Product): string => {
    const value = p.productCharacteristic?.find((c) => c.name === 'quantity')?.value;
    return value === undefined ? '' : String(value);
};

const TERMINATED = 'terminated';
const TERMINATE_FAILED = 'We could not end your product. Try again, or contact support if it keeps failing.';
/** How often the list is refetched while an ended product is still shown as active (Product Inventory catches up a moment later). */
const ENDING_POLL_MS = 2000;

/** The customer-facing rule of an end: pro-rata credit for the unused days, leftover kept as account credit, refund on request. */
const END_PRODUCT_RULE =
    'You will get a credit for the unused days of the billing period already started; the day you end the product counts as used. ' +
    'The credit is applied when your next bill is made. If it is more than what is due on that bill, the rest stays on your account as credit and offsets your future bills. ' +
    'It is not paid back to your card automatically: if you would rather have credit left on your account refunded, contact support and we will look at it with you.';

export default function MyProductsPage() {
    const [offset, setOffset] = useState(0);
    const confirmAction = useConfirm();
    const terminate = useTerminateProduct();
    // Products the customer ended in this visit: they read "Ending" until the list shows them terminated.
    const [ending, setEnding] = useState<ReadonlySet<string>>(new Set());
    const [endedName, setEndedName] = useState<string | null>(null);
    const noticeRef = useRef<HTMLDivElement>(null);
    const errorRef = useRef<HTMLDivElement>(null);
    // Poll only while a product ended here is still listed as not terminated.
    const pollWhileEnding = (page: ProductsPage | undefined): number | false =>
        page?.items.some((p) => ending.has(p.id) && p.status !== TERMINATED) ? ENDING_POLL_MS : false;
    const { data, isLoading, error, refetch } = useMyProducts({ offset, limit: PRODUCTS_PAGE_SIZE }, true, pollWhileEnding);
    // The catalog query is only a name lookup: if it fails or is slow the page shows offering ids.
    const { data: offerings } = useOfferings();

    const names = useMemo(() => new Map((offerings ?? []).map((o) => [o.id, o.name])), [offerings]);
    const products = useMemo(() => data?.items ?? [], [data]);
    const total = data?.total;
    // Exact when the service reports the total; otherwise a full page is the only "more" signal.
    const hasNext = total === undefined ? products.length === PRODUCTS_PAGE_SIZE : offset + products.length < total;
    const unavailable = isRouteOff(error);

    // The button the focus was on is replaced by the status text: move focus to the message that says what happened.
    useEffect(() => {
        if (endedName !== null) noticeRef.current?.focus();
    }, [endedName]);
    useEffect(() => {
        if (terminate.isError) errorRef.current?.focus();
    }, [terminate.isError]);

    const { mutate } = terminate;
    const onEndClick = useCallback(async (product: Product, label: string) => {
        const confirmed = await confirmAction({
            title: `End ${label}?`,
            message:
                'The product is taken out of service now and cannot be restarted: you would place a new order instead. ' + END_PRODUCT_RULE,
            confirmLabel: 'End product',
            cancelLabel: 'Keep product',
            tone: 'danger',
        });
        if (!confirmed) return;
        setEndedName(null);
        mutate(product.id, {
            onSuccess: () => {
                setEnding((prev) => new Set(prev).add(product.id));
                setEndedName(label);
            },
        });
    }, [confirmAction, mutate]);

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
            columnHelper.display({
                id: 'actions',
                header: 'Actions',
                size: 160,
                cell: (info) => {
                    const product = info.row.original;
                    if (product.status === TERMINATED) return null;
                    if (ending.has(product.id)) return <span className="my-products-muted">Ending...</span>;
                    const id = product.productOffering?.id;
                    const label = (id && names.get(id)) || id || 'this product';
                    return (
                        <Button
                            variant="danger"
                            size="sm"
                            aria-label={`End product ${label}`}
                            loading={terminate.isPending && terminate.variables === product.id}
                            disabled={terminate.isPending}
                            onClick={() => void onEndClick(product, label)}
                        >
                            End product
                        </Button>
                    );
                },
            }),
        ],
        [names, ending, terminate.isPending, terminate.variables, onEndClick],
    );

    const table = useReactTable({ data: products, columns, getCoreRowModel: getCoreRowModel() });

    return (
        <div className="my-products-page">
            <PageHeader title="My products" subtitle="The products you own, created when your orders complete" />
            {terminate.isError && (
                <div className="alert alert-danger" role="alert" tabIndex={-1} ref={errorRef} data-testid="end-product-error">
                    {saveErrorMessage(terminate.error, TERMINATE_FAILED)}
                </div>
            )}
            {endedName !== null && (
                <div className="alert alert-info" role="status" tabIndex={-1} ref={noticeRef} data-testid="end-product-notice">
                    {endedName} is being ended. Any credit for its unused days will be applied when your next bill is made.
                </div>
            )}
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
            <RecommendationsSection />
        </div>
    );
}
