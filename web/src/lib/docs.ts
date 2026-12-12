const DOCS_BASE = 'https://dockmesh.dev/docs/';

/**
 * URL of a page of the user docs: the path below docs/site without `.md`,
 * with an optional #anchor. docscheck resolves every call against
 * docs/site, so the argument has to be a string literal.
 */
export function docsUrl(path: string): string {
  return DOCS_BASE + path;
}
