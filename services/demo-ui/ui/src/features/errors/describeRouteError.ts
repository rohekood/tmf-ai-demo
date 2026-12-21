import { isRouteErrorResponse } from 'react-router-dom';

/** Technical description of a thrown route error, for the development-only details block. */
export function describeRouteError(error: unknown): string {
    if (isRouteErrorResponse(error)) return `${error.status} ${error.statusText}`;
    if (error instanceof Error) return error.stack ?? error.message;
    return String(error);
}
