-- saml_groups_delimited
-- NULL marks a provider last saved before this option existed; it counts as off.
ALTER TABLE saml_providers ADD COLUMN groups_delimited INTEGER;
