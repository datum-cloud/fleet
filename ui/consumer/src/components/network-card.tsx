import { hasServer, type AddressView, type MachineDetail } from '../types';
import { isInternal } from '../../../shared/addresses';
import { CopyButton, PortRow, useNow } from '../../../shared/ui';
import { NETWORK_WORDS } from '../../../shared/wording';
import { Card, CardContent } from '@datum-cloud/datum-ui/card';

/** One of the server's addresses, its family and a muted Primary or Internal mark, and Copy. */
function AddressRow({ address }: { address: AddressView }) {
  const internal = !address.primary && isInternal(address);
  return (
    <li
      className="flex min-h-9 items-center justify-between gap-3"
      data-testid="fleet-plugin-server-address"
      data-primary={address.primary || undefined}
      data-internal={internal || undefined}>
      <span className="flex min-w-0 flex-wrap items-baseline gap-x-2">
        <span className="font-mono text-sm wrap-anywhere">{address.address}</span>
        {address.family && <span className="text-muted-foreground text-xs">{address.family}</span>}
        {address.primary && <span className="text-muted-foreground text-xs">{NETWORK_WORDS.primary}</span>}
        {internal && <span className="text-muted-foreground text-xs">{NETWORK_WORDS.internal}</span>}
      </span>
      <CopyButton value={address.address} />
    </li>
  );
}

/**
 * The server's own addresses, then its ports: name, speed, and the network
 * attached with its addresses. Only a port that attaches or failed to is
 * marked.
 */
export function NetworkCard({ machine }: { machine: MachineDetail }) {
  const now = useNow();
  // As on the server card, only a server the Machine has now is described.
  const held = hasServer(machine);
  const ports = held ? machine.ports : [];
  const addresses = held ? machine.serverAddresses : [];
  return (
    <Card size="sm" className="min-w-0" role="region" aria-labelledby="fleet-network-title" data-testid="fleet-plugin-network">
      <CardContent className="flex flex-col gap-1">
        <h2 id="fleet-network-title" className="text-base font-semibold">
          {NETWORK_WORDS.title}
        </h2>
        {addresses.length > 0 && (
          <ul
            className={`m-0 flex list-none flex-col p-0 pb-1${ports.length ? ' border-b' : ''}`}
            aria-label={NETWORK_WORDS.addresses}
            data-testid="fleet-plugin-server-addresses">
            {addresses.map((a) => (
              <AddressRow key={`${a.address}/${a.prefixLength}`} address={a} />
            ))}
          </ul>
        )}
        {ports.length ? (
          <ul className="fleet-rows m-0 list-none p-0">
            {ports.map((port) => (
              <PortRow key={port.name} port={port} now={now} />
            ))}
          </ul>
        ) : (
          !addresses.length && <p className="text-muted-foreground py-2 text-sm">{NETWORK_WORDS.none}</p>
        )}
      </CardContent>
    </Card>
  );
}
