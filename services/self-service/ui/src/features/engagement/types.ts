/** A TMF681 CommunicationMessage as served by GET /api/me/notifications (Customer Engagement, relayed by the BFF). */
export interface Notification {
    id: string;
    /** The channel: `email` today. */
    messageType: string;
    /** The delivery state: initial, inProgress, completed or failed. */
    state: string;
    subject: string;
    content: string;
    /** When the channel took the message; absent until it was sent. */
    sendTime?: string;
    createdDate: string;
}

/** The caller's TMF658 LoyaltyAccount as served by GET /api/me/loyalty; `null` while the customer has none yet. */
export interface LoyaltyAccount {
    id: string;
    status: string;
    balance: { amount: number; unit: string };
    lastUpdate: string;
}
