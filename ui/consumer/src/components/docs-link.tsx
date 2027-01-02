import { BARE_METAL_DOCS_URL } from '../lib/docs';
import { LinkButton, type LinkButtonProps } from '@datum-cloud/datum-ui/button';

/** Opens the bare metal docs in a new tab. */
export function DocsLink(props: Pick<LinkButtonProps, 'type' | 'theme' | 'size'>) {
  return (
    <LinkButton {...props} href={BARE_METAL_DOCS_URL} target="_blank" rel="noopener noreferrer" data-testid="fleet-plugin-docs-link">
      Read the bare metal docs
    </LinkButton>
  );
}
