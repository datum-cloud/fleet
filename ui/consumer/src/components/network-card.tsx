import { hasServer, type MachineDetail } from '../types';
import { PortRow, useNow } from '../../../shared/ui';
import { NETWORK_WORDS } from '../../../shared/wording';
import { Card, CardContent } from '@datum-cloud/datum-ui/card';

/**
 * The server's ports: name, speed, the network attached and its addresses,
 * or "Not connected". Only a port that attaches or failed to is marked.
 */
export function NetworkCard({ machine }: { machine: MachineDetail }) {
  const now = useNow();
  // As on the server card, only a server the Machine has now is described.
  const ports = hasServer(machine) ? machine.ports : [];
  return (
    <Card size="sm" className="min-w-0" role="region" aria-labelledby="fleet-network-title" data-testid="fleet-plugin-network">
      <CardContent className="flex flex-col gap-1">
        <h2 id="fleet-network-title" className="text-base font-semibold">
          {NETWORK_WORDS.title}
        </h2>
        {ports.length ? (
          <ul className="fleet-rows m-0 list-none p-0">
            {ports.map((port) => (
              <PortRow key={port.name} port={port} now={now} />
            ))}
          </ul>
        ) : (
          <p className="text-muted-foreground py-2 text-sm">{NETWORK_WORDS.none}</p>
        )}
      </CardContent>
    </Card>
  );
}
