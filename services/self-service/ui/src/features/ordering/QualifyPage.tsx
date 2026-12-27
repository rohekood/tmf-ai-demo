import React, { useEffect, useState } from 'react';
import { useNavigate } from 'react-router-dom';
import { PageHeader } from '../../components/PageHeader/PageHeader';
import { isAxiosError } from 'axios';
import { useCheckQualification, useAddCartItem } from './api';
import { AddressForm, type AddressFormData } from './AddressForm';
import { OfferingCard } from './OfferingCard';
import { PageLoader } from '../../design-system/components/common/PageLoader';
import { useNotification } from '../../design-system/components/common/Toast';
import { useAuth } from '../../auth/context';
import { QUALIFY_RESUME_KEY, clearCartId, saveQualifiedService, setCartId } from './storage';
import { safeSessionItem } from '../../lib/safeStorage';
import { useCartId } from './useCartId';
import { useProvisioning } from '../provisioning/useProvisioning';
import './ordering.css';
import { Button } from '../../components/button/Button';

// No usable sessionStorage: the address is only remembered in memory (no resume after a reload).
const qualifyResume = safeSessionItem(QUALIFY_RESUME_KEY);

export default function QualifyPage() {
    const navigate = useNavigate();
    const { showToast } = useNotification();
    const { isAuthenticated, loginWithRedirect } = useAuth();
    const { mutate: checkQualify, isPending, data: result, error, reset, variables } = useCheckQualification();
    const { mutate: addToCart, isPending: isAddingToCart } = useAddCartItem();
    const existingCartId = useCartId();
    // The cart records the customer so the Pricing service can price the cart (customer tier).
    const { customerId } = useProvisioning();
    const [sessionExpired, setSessionExpired] = useState(false);
    const [redirectingToSignIn, setRedirectingToSignIn] = useState(false);

    const sessionId = result?.sessionId ?? null;

    // Restore the address entered before login (if any) as the initial form
    // value, so a returning user sees it prefilled.
    const [address, setAddress] = useState<AddressFormData>(() => {
        const saved = qualifyResume.get();
        if (saved) {
            try {
                return JSON.parse(saved) as AddressFormData;
            } catch {
                // Ignore malformed resume state.
            }
        }
        return { street: '', number: '', city: '', zip: '' };
    });

    // After returning from login, re-run qualification for the restored address
    // so the user resumes with customer pricing. The add-to-cart itself is not
    // auto-retried — the customer must confirm against the re-priced offers.
    useEffect(() => {
        if (!isAuthenticated) return;
        const saved = qualifyResume.get();
        if (!saved) return;
        qualifyResume.remove();
        try {
            checkQualify({ address: JSON.parse(saved) as AddressFormData });
        } catch {
            // Ignore malformed resume state.
        }
    }, [isAuthenticated, checkQualify]);

    const handleQualify = (e: React.FormEvent) => {
        e.preventDefault();
        setSessionExpired(false);
        checkQualify({ address });
    };

    const handleRecheck = () => {
        setSessionExpired(false);
        reset();
        checkQualify({ address });
    };

    const handleSelectOffering = (offeringId: string, offeringName: string) => {
        if (!sessionId) return;

        // Adding to cart requires an authenticated user. Anonymous visitors are
        // sent into the login flow; we stash the address so qualification can be
        // resumed (and re-priced for the customer) when they come back.
        if (!isAuthenticated) {
            qualifyResume.set(JSON.stringify(address));
            setRedirectingToSignIn(true);
            loginWithRedirect({
                appState: { returnTo: '/order/qualify' },
                authorizationParams: { screen_hint: 'login' },
            }).catch((err: unknown) => {
                console.error('Error starting sign in', err);
                setRedirectingToSignIn(false);
                showToast('Could not start sign in – try again', 'error');
            });
            return;
        }

        addToCart(
            { cartId: existingCartId, customerId, offeringId, quantity: 1, qualificationSessionId: sessionId },
            {
                onSuccess: (response) => {
                    if (response?.cartId) {
                        setCartId(response.cartId);
                        // The address that was actually qualified (not later edits to the form).
                        saveQualifiedService(response.cartId, variables?.address ?? address, offeringId, offeringName);
                    }
                    navigate('/order/cart');
                },
                onError: (err) => {
                    // This page is public (outside ProvisioningGate): a signed-in user with no customer yet
                    // is refused by the BFF and sent to the profile form, then back here.
                    if (isAxiosError(err) && err.response?.status === 403 && err.response.data?.code === 'CUSTOMER_NOT_PROVISIONED') {
                        navigate('/complete-profile', { state: { returnTo: '/order/qualify' } });
                        return;
                    }
                    if (isAxiosError(err) && err.response?.status === 422) {
                        // The stored cart is another account's (e.g. a shared browser): forget it so the next add starts a new one.
                        if (err.response.data?.code === 'CART_OF_OTHER_CUSTOMER') {
                            clearCartId();
                            showToast('That cart belongs to another account, so it was reset. Add the service again to start a new cart.', 'error');
                            return;
                        }
                        const errorCode = err.response.data?.error;
                        // Reserved contract: no backend emits SESSION_EXPIRED today (cart add is
                        // fire-and-forget over RabbitMQ, the BFF answers 202). Kept so a synchronous
                        // 422 SESSION_EXPIRED from the BFF shows the re-check banner.
                        if (errorCode === 'SESSION_EXPIRED') {
                            setSessionExpired(true);
                        } else {
                            showToast('Not available at your address', 'error');
                        }
                    } else {
                        showToast('Failed to add item – try again', 'error');
                    }
                },
            }
        );
    };

    return (
        <div className="page page--narrow">
            <PageHeader title="Service Qualification" subtitle="Enter your address to see available services." />

            {sessionExpired && (
                <div role="alert" className="alert alert-warning">
                    <span>
                        Session expired – please{' '}
                        <Button variant="link" onClick={handleRecheck}>re-check availability</Button>.
                    </span>
                    <Button variant="link" onClick={() => setSessionExpired(false)} aria-label="Dismiss">✕</Button>
                </div>
            )}

            <div className="card">
                <AddressForm
                    address={address}
                    onChange={setAddress}
                    onSubmit={handleQualify}
                    isPending={isPending}
                />
                {error && (
                    <div className="stack-sm mt-3">
                        <p className="field-error">Failed to check qualification. Please try again.</p>
                        <Button variant="primary" onClick={handleRecheck} className="btn--self-start">
                            Retry
                        </Button>
                    </div>
                )}
            </div>

            {result && result.status === 'Unqualified' && (
                <div className="card stack">
                    <h2 className="section-title">Service Not Available</h2>
                    <p className="muted">
                        {result.unavailabilityReason ?? 'The service is not available at the provided address.'}
                    </p>
                    {result.qualifiedOffers.length > 0 && (
                        <div className="grid-auto">
                            {result.qualifiedOffers.map((off) => (
                                <OfferingCard
                                    key={off.offeringId}
                                    offering={off}
                                    onAddToCart={() => handleSelectOffering(off.offeringId, off.offeringName)}
                                    isAddingToCart={isAddingToCart}
                                    isAuthenticated={isAuthenticated}
                                />
                            ))}
                        </div>
                    )}
                    <Button variant="primary" onClick={handleRecheck} className="btn--self-start">
                        Check Another Address
                    </Button>
                </div>
            )}

            {result && result.status === 'Qualified' && (
                <div className="stack">
                    <h2 className="section-title">Available Offerings</h2>
                    {/* Always mounted so assistive tech registers the live region before the text appears. */}
                    <p role="status" aria-atomic="true" className="muted qualify-redirect-status">
                        {redirectingToSignIn ? 'Redirecting to sign in…' : ''}
                    </p>
                    {result.qualifiedOffers.length === 0 ? (
                        <p className="muted">
                            No offerings available for this address. Try another address above.
                        </p>
                    ) : (
                        <div className="grid-auto">
                            {result.qualifiedOffers.map((off) => (
                                <OfferingCard
                                    key={off.offeringId}
                                    offering={off}
                                    onAddToCart={() => handleSelectOffering(off.offeringId, off.offeringName)}
                                    isAddingToCart={isAddingToCart}
                                    isAuthenticated={isAuthenticated}
                                />
                            ))}
                        </div>
                    )}
                </div>
            )}

            {(isPending || isAddingToCart) && <PageLoader />}
        </div>
    );
}
