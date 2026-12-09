import { useCallback, useState } from "react";
import {
  api, type Certificate, type MCPServer, type Operation, type PendingRegistration,
  type Plugin, type PluginInstance, type TunnelStatus, type UpdateStatus,
} from "@/lib/api";
import { usePoll } from "@/lib/hooks";
import { Link } from "@/lib/router";
import { useCanFn } from "@/lib/session";
import { brief, healthReason } from "@/lib/health";
import { Section } from "./chrome";
import { StatusDot, type Tone } from "./status";
import { Card, CardContent } from "@/components/ui/card";

/**
 * What went wrong, as the end of a line that has already named the thing:
 * the kind of trouble when the message says, or a quoted line of it when it
 * does not. The whole message is on the page the line links to.
 */
function why(message: string | undefined): string {
  const text = message?.trim();
  if (!text) return ".";
  const reason = healthReason(text);
  return reason ? `: ${reason}.` : `: “${brief(text)}”`;
}

/** The first sentence of something written for a person, for a line. */
function lead(text: string | undefined): string {
  const m = /^(.+?[.!?])(\s|$)/.exec(text?.trim() ?? "");
  return m ? ` ${m[1]}` : text?.trim() ? ` ${text.trim()}` : "";
}

/** One thing somebody should look at, and where to look. */
export interface Item {
  key: string;
  tone: Tone;
  text: string;
  to: string;
  linkLabel: string;
}

/**
 * What an operator needs, given everything the console has to hand. Pure,
 * so a test can hand it a deployment and read the list.
 */
export function attention(input: {
  admin: boolean;
  plugins: Plugin[];
  instances: PluginInstance[];
  tunnels: TunnelStatus[];
  unknown: Operation[];
  registrations: PendingRegistration[];
  servers: MCPServer[];
  certificates: Certificate[];
  updates: UpdateStatus | null;
  chainBrokenAt: number | null;
}): Item[] {
  const out: Item[] = [];
  const plural = (n: number, one: string, many: string) => `${n} ${n === 1 ? one : many}`;

  // The order is the order of consequence: a change that may have landed
  // and nobody knows comes before a version number.
  if (input.chainBrokenAt !== null) {
    out.push({
      key: "chain", tone: "problem",
      text: `The audit log has been altered, starting at entry ${input.chainBrokenAt}.`,
      to: "/audit", linkLabel: "Audit",
    });
  }
  if (input.unknown.length > 0) {
    out.push({
      key: "unknown", tone: "attention",
      text: `${plural(input.unknown.length, "change", "changes")} may or may not have gone through. Check before trying again.`,
      to: "/approvals?state=indeterminate", linkLabel: "See them",
    });
  }
  for (const p of input.plugins) {
    if (p.health === "healthy") continue;
    out.push({
      key: `plugin:${p.name}`, tone: p.health === "degraded" ? "attention" : "problem",
      // The plugin and the kind of trouble. The diagnosis is the plugin's own
      // paragraph and lives on its page; when it cannot be read as a kind,
      // a line of it is quoted, because the plugin wrote it.
      text: `${p.name} ${p.health === "degraded" ? "is having trouble" : "isn't working"}${why(p.health_message)}`,
      to: `/plugins/${encodeURIComponent(p.name)}`, linkLabel: p.name,
    });
  }
  const waiting = input.instances.filter((i) => i.enabled && !i.mounted);
  if (waiting.length > 0) {
    out.push({
      key: "instances", tone: "attention",
      text: `Waiting on settings: ${waiting.map((i) => i.name).join(", ")}.`,
      to: "/plugins", linkLabel: "Plugins",
    });
  }
  const name = (t: TunnelStatus) => t.plugin ? `The ${t.plugin} connector` : "The connector for everything";
  for (const t of input.tunnels) {
    if (t.upstream === "missing") {
      out.push({
        key: `tunnel-gone:${t.tunnel_id}`, tone: "problem",
        text: `${name(t)} uses a tunnel this account can't reach.`,
        to: "/tunnels", linkLabel: "Tunnels",
      });
    } else if (t.state === "failed" && !t.next_retry_at) {
      out.push({
        key: `tunnel-failed:${t.tunnel_id}`, tone: "problem",
        text: `${name(t)} has stopped.${lead(t.message)}`,
        to: "/tunnels", linkLabel: "Tunnels",
      });
    } else if (t.state === "failed") {
      out.push({
        key: `tunnel-retrying:${t.tunnel_id}`, tone: "attention",
        text: `${name(t)} is down. Retrying.`,
        to: "/tunnels", linkLabel: "Tunnels",
      });
    } else if (t.degraded) {
      out.push({
        key: `tunnel-degraded:${t.tunnel_id}`, tone: "attention",
        text: `${name(t)} is connected, but nothing is getting through.`,
        to: "/tunnels", linkLabel: "Tunnels",
      });
    }
  }
  for (const s of input.servers) {
    if (s.pending > 0) {
      out.push({
        key: `pending:${s.name}`, tone: "attention",
        text: `${s.name} has ${plural(s.pending, "new tool", "new tools")} waiting to be allowed.`,
        to: `/plugins/${encodeURIComponent(s.name)}`, linkLabel: s.name,
      });
    }
    if (s.enabled && s.discovery.error?.trim()) {
      out.push({
        key: `discovery:${s.name}`, tone: "attention",
        text: `${s.name} couldn't list its tools${why(s.discovery.error)}`,
        to: `/plugins/${encodeURIComponent(s.name)}`, linkLabel: s.name,
      });
    }
  }
  if (input.admin && input.registrations.length > 0) {
    out.push({
      key: "registrations", tone: "info",
      text: `${plural(input.registrations.length, "person is", "people are")} waiting for an account: ${input.registrations.map((r) => r.email).join(", ")}.`,
      to: "/settings/authentication", linkLabel: "Decide",
    });
  }
  const certs = input.certificates.filter((c) => c.status === "expiring" || c.status === "expired");
  if (input.admin && certs.length > 0) {
    const expired = certs.filter((c) => c.status === "expired").length;
    out.push({
      key: "certificates", tone: expired > 0 ? "problem" : "attention",
      text: expired > 0
        ? `${plural(expired, "trusted certificate has", "trusted certificates have")} expired.`
        : `${plural(certs.length, "trusted certificate expires", "trusted certificates expire")} soon.`,
      to: "/settings/certificates", linkLabel: "Certificates",
    });
  }
  if (input.updates?.update_available && input.updates.latest) {
    out.push({
      key: "update", tone: "info",
      text: `mcpd ${input.updates.latest} is available (you have ${input.updates.current}).`,
      to: "/system", linkLabel: "System",
    });
  }
  return out;
}

/**
 * What needs somebody, given what the overview already holds plus the sources
 * only this list asks about.
 *
 * A hook rather than state inside the component, because the sentence at the
 * top of the overview counts these items and a component that kept them to
 * itself would have the page saying "everything is working" above a list of
 * things that are not.
 *
 * Each source is asked on its own and a failure drops that source rather than
 * the list -- a certificate list that cannot be read is not a reason to hide a
 * failed connector.
 */
export function useAttention({ plugins, instances, tunnels }: {
  plugins: Plugin[];
  instances: PluginInstance[];
  tunnels: TunnelStatus[];
}): Item[] {
  const can = useCanFn();
  const access = can("access:read");
  const pluginsWrite = can("plugins:read");
  const history = can("history:read");
  const admin = access;
  const [unknown, setUnknown] = useState<Operation[]>([]);
  const [registrations, setRegistrations] = useState<PendingRegistration[]>([]);
  const [servers, setServers] = useState<MCPServer[]>([]);
  const [certificates, setCertificates] = useState<Certificate[]>([]);
  const [updates, setUpdates] = useState<UpdateStatus | null>(null);
  const [chainBrokenAt, setChainBrokenAt] = useState<number | null>(null);

  const load = useCallback(() => {
    // Each question only where the answer would be given. A refusal is
    // swallowed either way, but a page that asks for what it cannot see is
    // a page that logs a 403 on every visit.
    if (can("approvals:read")) {
      api.operations("indeterminate", 50).then((r) => setUnknown(r.operations ?? [])).catch(() => undefined);
    }
    if (pluginsWrite) {
      api.mcpServers().then((r) => setServers(r.servers ?? [])).catch(() => undefined);
      api.certificates().then((r) => setCertificates(r.certificates ?? [])).catch(() => undefined);
    }
    if (can("system:read")) api.updates().then(setUpdates).catch(() => undefined);
    if (access) api.registrations().then((r) => setRegistrations(r.registrations ?? [])).catch(() => undefined);
    if (history) api.verifyAudit().then((c) => setChainBrokenAt(c.intact ? null : c.broken_at)).catch(() => undefined);
  }, [can, access, pluginsWrite, history]);
  usePoll(load, 30_000);

  return attention({
    admin, plugins, instances, tunnels, unknown, registrations, servers,
    certificates, updates, chainBrokenAt,
  });
}

/**
 * The list itself. Nothing at all renders when nothing needs anybody: the
 * sentence at the top of the overview already says so, and a card headed
 * "Needs attention" reporting none is the loudest way to say quiet.
 *
 * Nothing here is an action; every line is a place to go and read.
 */
export function Attention({ items }: { items: Item[] }) {
  if (items.length === 0) return null;

  return (
    <Section title="Needs attention" description="Worst first.">
      <Card>
        <CardContent>
          <ul className="space-y-2">
            {items.map((item) => (
              <li key={item.key} className="flex items-start gap-2.5 text-sm">
                <StatusDot tone={item.tone} className="mt-2" />
                <span className="min-w-0 flex-1">{item.text}</span>
                <Link
                  to={item.to}
                  className="shrink-0 text-primary hover:underline"
                >
                  {item.linkLabel}
                </Link>
              </li>
            ))}
          </ul>
        </CardContent>
      </Card>
    </Section>
  );
}
