/** A TMF637 Product as served by GET /api/me/products (Product Inventory, relayed by the BFF). */
export interface Product {
    id: string;
    href?: string;
    status: string;
    creationDate?: string;
    /** The offering the customer bought; absent when the order item had none. */
    productOffering?: { id: string };
    /** `quantity` is the only characteristic Product Inventory records today. */
    productCharacteristic?: { name: string; value: number | string }[];
}
