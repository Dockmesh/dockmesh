-- sso_group_mappings_trimmed
-- Sign-in ignores outer whitespace of group names, so a name that is only
-- whitespace can never match. The data step trims the others.
DELETE FROM oidc_provider_group_mappings WHERE trim(group_value, ' ' || char(9) || char(10) || char(13)) = '';
DELETE FROM saml_provider_group_mappings WHERE trim(group_value, ' ' || char(9) || char(10) || char(13)) = '';
DELETE FROM ldap_provider_group_mappings WHERE trim(group_value, ' ' || char(9) || char(10) || char(13)) = '';
DELETE FROM oauth2_provider_group_mappings WHERE trim(group_value, ' ' || char(9) || char(10) || char(13)) = '';
