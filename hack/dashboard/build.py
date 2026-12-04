"""Builds charts/leash/files/grafana-dashboard.json. Run: python3 hack/dashboard/build.py"""
import json, pathlib

PROM = {"type": "prometheus", "uid": "${prometheus}"}
LOKI = {"type": "loki", "uid": "${loki}"}
SEL = 'namespace=~"$namespace", policy=~"$policy"'
AUDIT = '$log_selector |= "leash.audit" | json | type="leash.audit" | namespace=~"$namespace" | policy=~"$policy"'
REFUSED = 'decision=~"denied|budget_exhausted|approval_denied|approval_error"'

panels, pid = [], [0]
def panel(kind, title, x, y, w, h, targets, ds, **extra):
    pid[0] += 1
    p = {"id": pid[0], "type": kind, "title": title, "datasource": ds,
         "gridPos": {"x": x, "y": y, "w": w, "h": h}, "targets": targets}
    p.update(extra)
    panels.append(p)

def prom(expr, legend="", instant=False):
    t = {"datasource": PROM, "expr": expr, "legendFormat": legend, "refId": "A"}
    if instant: t.update(instant=True, range=False)
    return t

def loki(expr, instant=False):
    t = {"datasource": LOKI, "expr": expr, "refId": "A", "queryType": "instant" if instant else "range"}
    return t

def stat(title, x, expr, color, desc, unit="short"):
    panel("stat", title, x, 0, 6, 4, [prom(expr, instant=True)], PROM, description=desc,
          fieldConfig={"defaults": {"unit": unit, "color": {"mode": "fixed", "fixedColor": color}}, "overrides": []},
          options={"reduceOptions": {"calcs": ["lastNotNull"]}, "colorMode": "value", "graphMode": "none", "textMode": "value"})

stat("Requests", 0, f'sum(increase(leash_gateway_requests_total{{{SEL}}}[$__range]))', "blue",
     "Model and MCP requests through the gateway in the selected time range.")
stat("Refused", 6, f'sum(increase(leash_gateway_requests_total{{{SEL}, outcome=~"denied|budget_exhausted|approval_denied|approval_error"}}[$__range]))', "red",
     "Requests Leash refused: off-policy models or tools, exhausted budgets, and tool calls a human denied.")
stat("Tokens", 12, f'sum(increase(leash_gateway_tokens_total{{{SEL}}}[$__range]))', "purple",
     "Model tokens (input and output) used in the selected time range.")
stat("Tool calls approved by a human", 18, f'sum(increase(leash_gateway_requests_total{{{SEL}, kind="mcp", outcome="approved"}}[$__range]))', "green",
     "MCP tool calls that needed approval and were approved.")

ts = lambda unit="short": {"defaults": {"unit": unit, "custom": {"fillOpacity": 10, "lineWidth": 2}}, "overrides": []}
legend = {"legend": {"displayMode": "list", "placement": "bottom"}, "tooltip": {"mode": "multi", "sort": "desc"}}
panel("timeseries", "Requests by outcome", 0, 4, 12, 8,
      [prom(f'sum by (kind, outcome) (rate(leash_gateway_requests_total{{{SEL}}}[$__rate_interval]))', "{{kind}} {{outcome}}")],
      PROM, fieldConfig=ts("reqps"), options=legend)
panel("timeseries", "Tokens by model", 12, 4, 12, 8,
      [prom(f'sum by (model) (rate(leash_gateway_tokens_total{{{SEL}}}[$__rate_interval])) * 60', "{{model}}")],
      PROM, fieldConfig=ts("short"), options=legend, description="Tokens per minute.")
panel("bargauge", "Tokens by policy", 0, 12, 8, 8,
      [prom(f'sort_desc(sum by (namespace, policy) (increase(leash_gateway_tokens_total{{{SEL}}}[$__range])))', "{{namespace}}/{{policy}}", instant=True)],
      PROM, options={"orientation": "horizontal", "displayMode": "gradient", "reduceOptions": {"calcs": ["lastNotNull"]}})
panel("bargauge", "Top tools called", 8, 12, 8, 8,
      [loki(f'topk(10, sum by (server, tool) (count_over_time({AUDIT} | action="mcp.call" | decision="allowed" [$__range])))', instant=True)],
      LOKI, options={"orientation": "horizontal", "displayMode": "gradient", "reduceOptions": {"calcs": ["lastNotNull"]}},
      fieldConfig={"defaults": {"displayName": "${__field.labels.server}/${__field.labels.tool}"}, "overrides": []})
panel("bargauge", "Most refused", 16, 12, 8, 8,
      [loki(f'topk(10, sum by (namespace, pod) (count_over_time({AUDIT} | {REFUSED} [$__range])))', instant=True)],
      LOKI, options={"orientation": "horizontal", "displayMode": "gradient", "reduceOptions": {"calcs": ["lastNotNull"]}},
      fieldConfig={"defaults": {"displayName": "${__field.labels.namespace}/${__field.labels.pod}", "color": {"mode": "fixed", "fixedColor": "red"}}, "overrides": []},
      description="Agent pods with the most refused calls.")
fmt = '{{.decision}} {{.action}} {{.namespace}}/{{.pod}} {{if .model}}model={{.model}} {{end}}{{if .server}}{{.server}}/{{.tool}} {{end}}{{if .reason}}— {{.reason}}{{end}}'
logopts = {"showTime": True, "wrapLogMessage": True, "sortOrder": "Descending", "enableLogDetails": True}
panel("logs", "Refusals", 0, 20, 12, 10, [loki(f'{AUDIT} | {REFUSED} | line_format `{fmt}`')], LOKI, options=logopts,
      description="Every refused model or tool call, with the reason.")
panel("logs", "Kill switch", 12, 20, 12, 10,
      [loki(f'{AUDIT} | action=~"policy.freeze|policy.unfreeze" | line_format `{{{{.action}}}} {{{{.namespace}}}}/{{{{.policy}}}} — {{{{.reason}}}}`')],
      LOKI, options=logopts, description="Freezes and unfreezes, from the operator.")
panel("logs", "Audit trail", 0, 30, 24, 12, [loki(f'{AUDIT} | action!="model.usage" | line_format `{fmt}`')], LOKI, options=logopts,
      description="Every decision the gateway and operator made. Open a line for all its fields.")
panel("timeseries", "Spend by model", 0, 42, 12, 8,
      [prom(f'sum by (model) (increase(leash_gateway_cost_usd_total{{{SEL}}}[1h]))', "{{model}}")],
      PROM, fieldConfig=ts("currencyUSD"), options=legend,
      description="Dollars per hour, for models with a price in the gateway config.")
panel("bargauge", "Spend by policy", 12, 42, 12, 8,
      [prom(f'sort_desc(sum by (namespace, policy) (increase(leash_gateway_cost_usd_total{{{SEL}}}[$__range])))', "{{namespace}}/{{policy}}", instant=True)],
      PROM, options={"orientation": "horizontal", "displayMode": "gradient", "reduceOptions": {"calcs": ["lastNotNull"]}},
      fieldConfig={"defaults": {"unit": "currencyUSD"}, "overrides": []},
      description="Dollars spent in the selected time range, for models with a price in the gateway config.")

def dsvar(name, label, typ):
    return {"name": name, "label": label, "type": "datasource", "query": typ, "current": {}, "hide": 0}
templating = [
    dsvar("prometheus", "Prometheus", "prometheus"),
    dsvar("loki", "Loki", "loki"),
    {"name": "namespace", "label": "Namespace", "type": "query", "datasource": PROM, "refresh": 2,
     "query": {"query": "label_values(leash_gateway_requests_total, namespace)", "refId": "ns"},
     "definition": "label_values(leash_gateway_requests_total, namespace)",
     "includeAll": True, "multi": True, "allValue": ".*", "current": {"text": "All", "value": "$__all"}},
    {"name": "policy", "label": "Policy", "type": "query", "datasource": PROM, "refresh": 2,
     "query": {"query": 'label_values(leash_gateway_requests_total{namespace=~"$namespace"}, policy)', "refId": "policy"},
     "definition": 'label_values(leash_gateway_requests_total{namespace=~"$namespace"}, policy)',
     "includeAll": True, "multi": True, "allValue": ".*", "current": {"text": "All", "value": "$__all"}},
    {"name": "log_selector", "label": "Leash log stream", "type": "textbox", "query": '{namespace="leash-system"}',
     "current": {"text": '{namespace="leash-system"}', "value": '{namespace="leash-system"}'},
     "description": "Loki stream selector for the Leash operator and gateway logs."},
]
dash = {
    "title": "Leash", "uid": "leash-overview", "tags": ["leash", "ai-agents"], "schemaVersion": 39, "version": 1,
    "editable": True, "graphTooltip": 1, "time": {"from": "now-24h", "to": "now"}, "refresh": "1m",
    "description": "What your AI agents did through Leash: requests, tokens, refusals, approvals and kill-switch changes.",
    "templating": {"list": templating}, "panels": panels, "annotations": {"list": [{
        "name": "Kill switch", "datasource": LOKI, "enable": True, "iconColor": "red",
        "expr": f'{AUDIT} | action=~"policy.freeze|policy.unfreeze"',
        "titleFormat": "{{action}}", "textFormat": "{{namespace}}/{{policy}}"}]},
}
out = pathlib.Path(__file__).resolve().parents[2] / "charts/leash/files/grafana-dashboard.json"
out.write_text(json.dumps(dash, indent=2) + "\n")
print(out)
