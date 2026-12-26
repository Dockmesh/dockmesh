---
title: Users
description: Create, invite and remove user accounts, give them access, reset passwords, and get back in when no admin can sign in.
---

Every person who uses Dockmesh gets an account. An account alone gives no access: access comes from **assignments**, a role on everything, a host, a host tag, a stack or a cluster. What each role allows is in [Permissions](../concepts/permissions.md).

Accounts are managed under **Users & roles**. You need Users & roles: View to see the page and Users & roles: Manage on everything to change something there.

## The first admin

The setup wizard creates the first account with the role Admin on everything. See [Set up the server](../install/setup.md#admin-account).

Create a second admin soon. If everyone else signs in through [single sign-on](../features/sso.md), keep one local admin as the way back in.

## Add a user

**Add user** creates an account with a username and an initial password, which you pass on yourself. Pick a role and the scope it applies to, or **No access yet** to assign something later.

**Invite** creates one link per email address instead, all with the same role and scope; without an address you get a single link. Whoever has the link can use it, and it stays valid only while the person who created it may still give that access. The recipient opens the link and chooses username and password. A link works once and expires after 1, 3 or 7 days. Dockmesh doesn't send the links: copy them from the dialog, they are shown once. Open invites are on the **Invites** tab, where you can revoke them.

Users from an identity provider don't have to be created. Their account appears at the first sign-in, unless **Auto-create accounts on first SSO sign-in** is off. Their access follows the [group mappings](../features/sso.md#roles-from-groups); without a matching group they get the provider's default role on everything.

You can only give access you hold yourself.

## Change access

Open the user and select **Add assignment**. A user can have several assignments; they add up. The **Access** tab lists them, shows the resulting permissions and has an **Access check** that answers whether the user can do something on a host or stack, and why. A change takes effect immediately.

Assignments marked with an identity provider are replaced at the user's next sign-in. To stop that, use **Stop updating from groups** on the **Overview** tab.

## Passwords, 2FA and sessions

Users change their own password, two-factor authentication and sessions on the **My account** page. Admins find these on the user's **Sessions & 2FA** tab:

| Action | Effect |
|---|---|
| **Reset password…** | Sets a new password and signs the user out everywhere |
| **Unlock** | Ends a lock after too many failed sign-ins. Shown while the account is locked |
| **Turn off 2FA…** | The password alone is enough until the user turns 2FA on again |
| **End**, **Sign out everywhere…** | Ends one or all sessions |

API tokens keep working after a password reset or a sign-out. If an account may be compromised, revoke its tokens on the **API tokens** tab as well.

To manage a user you must be able to grant every assignment that user has. Password rules, lockout and session lifetimes are described in [Authentication](../features/authentication.md).

## Delete a user

**Delete** in the user's row menu, or on the **Sessions & 2FA** tab, removes the account with its assignments and sessions, and its API tokens stop working. You can't delete your own account or the last one with an admin role on everything, and you can't remove that last admin assignment either.

## Get back in from the server

These commands run on the Dockmesh server and need no sign-in:

```bash
sudo -u dockmesh dockmesh admin list-users
sudo -u dockmesh dockmesh admin reset-password --user <name>
sudo -u dockmesh dockmesh admin unlock --user <name>
```

If no admin is left who can sign in, for example because the identity provider is down or the only admin lost the authenticator app and the recovery codes, create a local one and restart the service. Without the restart the new account can sign in, but its role has no effect yet:

```bash
sudo -u dockmesh dockmesh admin create --username <name> --role admin
sudo systemctl restart dockmesh
```

If the server runs in a container:

```bash
docker exec -it <container> /app/dockmesh admin create --username <name> --role admin
docker restart <container>
```

See [dockmesh CLI](../reference/dockmesh-cli.md#admin) for all options.
