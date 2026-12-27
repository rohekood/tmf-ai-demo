import { LogOut } from "lucide-react";
import { useAuth } from "../../auth/context";
import { Button } from "../button/Button";

export const LogoutButton = () => {
    const { logout } = useAuth();

    return (
        <Button
            variant="icon-danger"
            onClick={() => logout({ logoutParams: { returnTo: window.location.origin } })}
            title="Log Out"
            aria-label="Log out"
        >
            <LogOut size={16} />
        </Button>
    );
};
