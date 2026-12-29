// A server's hardware as the machine page shows it. Every part and field may be
// missing, because Fleet reports what the server's own controller says.

import type { Hardware, MachineDrive } from '../../shared/fleet-api';

export interface Drive {
  /** Absent when not reported or not readable. */
  bytes?: number;
  /** NVMe, SSD or HDD; absent when not reported. */
  type?: MachineDrive['type'];
  /** The drive an install writes. */
  boot?: boolean;
}

export interface ServerHardware {
  cores?: number;
  architecture?: string;
  /** Such as "AMD EPYC 9745". */
  cpuModel?: string;
  /** Such as "1,152 GiB". */
  memory?: string;
  /** One line per kind, such as "4 × Example A100 · 80Gi". */
  gpus: string[];
  drives: Drive[];
  nvme: boolean;
  /** How many network ports were reported. */
  ports: number;
}

const UNITS: Record<string, number> = {
  '': 1, k: 1e3, M: 1e6, G: 1e9, T: 1e12, P: 1e15, E: 1e18,
  Ki: 2 ** 10, Mi: 2 ** 20, Gi: 2 ** 30, Ti: 2 ** 40, Pi: 2 ** 50, Ei: 2 ** 60,
};

/** The bytes of a Kubernetes quantity such as "937692504Ki". */
export function parseBytes(quantity: string | undefined): number | undefined {
  const [, number, unit] = /^(\d+(?:\.\d+)?(?:[eE]\d+)?)([KMGTPE]i|[kMGTPE])?$/.exec(quantity?.trim() ?? '') ?? [];
  const bytes = Number(number) * UNITS[unit ?? ''];
  return bytes > 0 && Number.isFinite(bytes) ? bytes : undefined;
}

const plain = (value: number, digits: number) => value.toLocaleString('en-US', { maximumFractionDigits: digits });

/** Drive sizes are sold in decimal units: "960 GB", "3.84 TB". */
export function formatDrive(bytes: number, digits = 2): string {
  // 999.5 GB and more rounds to 1 TB.
  return bytes >= 999.5e9 ? `${plain(bytes / 1e12, digits)} TB` : `${plain(bytes / 1e9, 0)} GB`;
}

/** Memory is sold in binary units: "1,152 GiB". An unreadable value shows as it is. */
export function formatMemorySize(quantity: string | undefined): string | undefined {
  const bytes = parseBytes(quantity);
  return bytes ? `${plain(bytes / 2 ** 30, 1)} GiB` : quantity?.trim() || undefined;
}

/** The model without padding, trademarks, core count and clock, which other figures give or no one asks for. */
export function cpuName(model: string | undefined): string | undefined {
  return (
    model
      ?.replace(/\((?:R|TM)\)/gi, ' ')
      .replace(/\s+@.*$/, '')
      .replace(/\s\d+-Core\b/i, ' ')
      .replace(/\b(?:Processor|CPU)\b/gi, ' ')
      .replace(/\s+/g, ' ')
      .trim() || undefined
  );
}

const toDrive = ({ sizeBytes, type, boot }: Partial<MachineDrive>): Drive => ({
  bytes: typeof sizeBytes === 'number' && sizeBytes > 0 ? sizeBytes : undefined,
  ...(type && { type }),
  ...(boot && { boot: true }),
});

/** The server's hardware, with its drives from the Machine's drive summary. */
export function toServerHardware(hw: Hardware | undefined, storage?: Partial<MachineDrive>[]): ServerHardware | undefined {
  if (!hw) return undefined;
  const { cpu, memory } = hw;
  const drives = (storage ?? []).map(toDrive);
  const count = (value: number | null | undefined) => (typeof value === 'number' && value > 0 ? value : undefined);
  const gpus = new Map<string, number>();
  for (const { vendor, model, memory: size } of hw.gpus ?? []) {
    const text = [[vendor, model].filter(Boolean).join(' '), size].filter(Boolean).join(' · ') || 'GPU';
    gpus.set(text, (gpus.get(text) ?? 0) + 1);
  }
  const hardware: ServerHardware = {
    cores: count(cpu?.cores),
    architecture: cpu?.architecture || undefined,
    cpuModel: cpuName(cpu?.model),
    memory: formatMemorySize(memory?.capacity),
    gpus: [...gpus].map(([text, number]) => `${number} × ${text}`),
    drives,
    nvme: drives.length > 0 && drives.every((drive) => drive.type === 'NVMe'),
    ports: hw.interfaces?.length ?? 0,
  };
  const known = [hardware.cores, hardware.cpuModel, hardware.architecture, hardware.memory];
  return known.some(Boolean) || hardware.gpus.length + hardware.drives.length + hardware.ports > 0 ? hardware : undefined;
}

/** The size of all drives together, or nothing when one of them has none. */
export function totalStorage(drives: Drive[]): string | undefined {
  if (drives.length === 0 || drives.some(({ bytes }) => !bytes)) return undefined;
  const total = drives.reduce((sum, { bytes = 0 }) => sum + bytes, 0);
  return formatDrive(total, total < 10e12 ? 2 : 1);
}

/** "2 × 960 GB, 4 × 3.84 TB HDD". NVMe is left out: the drive count says it. */
export function driveSummary(drives: Drive[], unknownSize: string): string {
  const groups = new Map<string, number>();
  for (const { bytes, type } of drives) {
    const text = [bytes ? formatDrive(bytes) : unknownSize, type === 'NVMe' ? undefined : type].filter(Boolean).join(' ');
    groups.set(text, (groups.get(text) ?? 0) + 1);
  }
  return [...groups].map(([text, number]) => `${number} × ${text}`).join(', ');
}
