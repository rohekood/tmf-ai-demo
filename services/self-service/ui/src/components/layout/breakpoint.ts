// Single TS source for the drawer/desktop breakpoint. CSS cannot import it, so
// Layout.css and Sidebar.css repeat `max-width: DRAWER_MAX_WIDTH_PX px`; breakpoint.test.ts
// fails if either file drifts from this value.
export const DRAWER_MAX_WIDTH_PX = 768
export const DESKTOP_QUERY = `(min-width: ${DRAWER_MAX_WIDTH_PX + 1}px)`
