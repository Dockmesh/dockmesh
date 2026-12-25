Dockmesh 0.6.5 is a security release. It matters to you if

- people sign in through LDAP and turned on two-factor authentication in Dockmesh: the LDAP password alone was enough to sign them in, or
- the Dockmesh server runs in a container with a named volume, and users who aren't admins may browse volumes, manage backups or migrate stacks: they could read the server's data. Installations made with the install script or the compose file from the repository are not affected.

Both fixes are in the server. A smaller fix for volume previews and downloads concerns all installations and is in the agents too, so update the server and then the agents (Hosts → Upgrade).
