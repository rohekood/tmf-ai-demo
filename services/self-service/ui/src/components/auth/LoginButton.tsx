import { useAuth } from "../../auth/context";
import { useNotification } from "../../design-system/components/common/Toast";
import { Button } from '../button/Button';

export const LoginButton = () => {
    const { loginWithRedirect, enabled } = useAuth();
    const { showToast } = useNotification();

    return (
        <Button
            variant="primary"
            block
            disabled={!enabled}
            onClick={() => loginWithRedirect({
                authorizationParams: {
                    screen_hint: 'login'
                }
            }).catch((err: unknown) => {
                console.error('Error starting sign in', err);
                showToast('Could not start sign in – try again', 'error');
            })}
        >
            Log In
        </Button>
    );
};
