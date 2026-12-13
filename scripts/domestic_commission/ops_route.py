"""Pure, tenant-scoped OPS finance route preparation; never calls production."""
import copy
import re

TENANT = "tenant_37d7eee224105e97"
HOST = "ops.nexus-reach.com"
ROUTE_ID = "domestic-product-commission-finance"
PATTERN = r"^/api/v1/tenant/tenant_37d7eee224105e97/agency-center/domestic-commission/agencies/[^/]+/withdrawals(/.*)?$"
PATH_HINT = "/api/v1/tenant/tenant_37d7eee224105e97/agency-center/domestic-commission/agencies/*/withdrawals"
PATH_HINTS = [PATH_HINT, PATH_HINT + "/*"]
BEGIN = "    # BEGIN DOMESTIC PRODUCT COMMISSION FINANCE"
END = "    # END DOMESTIC PRODUCT COMMISSION FINANCE"


def validate(tenant, writer):
    if tenant != TENANT:
        raise ValueError("exact domestic product tenant required")
    if not isinstance(writer, str) or len(writer) > 63 or not re.fullmatch(
        r"tokenops-[a-z0-9]+(?:-[a-z0-9]+)*-(?:blue|green|recovery)", writer
    ):
        raise ValueError("explicit reviewed OPS slot hostname required")


def finance_route(tenant, writer):
    validate(tenant, writer)
    return {
        "@id": ROUTE_ID,
        "match": [{"path": PATH_HINTS.copy(), "path_regexp": {"name": "domestic_commission_finance", "pattern": PATTERN}}],
        "handle": [{
            "handler": "reverse_proxy",
            "upstreams": [{"dial": writer + ":8765"}],
            "headers": {"response": {"set": {"X-Ops-Finance-Slot": [writer]}}},
            "transport": {"protocol": "http", "keep_alive": {"enabled": False}},
        }],
        "terminal": True,
    }


def contains_proxy(value):
    if isinstance(value, dict):
        return value.get("handler") == "reverse_proxy" or any(contains_proxy(v) for v in value.values())
    if isinstance(value, list):
        return any(contains_proxy(v) for v in value)
    return False


def transform_host_route(host_route, tenant, writer):
    node = finance_route(tenant, writer)
    if host_route.get("match") != [{"host": [HOST]}] or len(host_route.get("handle", [])) != 1:
        raise ValueError("exact product OPS host route required")
    handler = host_route["handle"][0]
    if handler.get("handler") != "subroute" or not isinstance(handler.get("routes"), list):
        raise ValueError("expected OPS subroute")
    result = copy.deepcopy(host_route)
    routes = result["handle"][0]["routes"]
    existing = [i for i, route in enumerate(routes) if route.get("@id") == ROUTE_ID]
    if len(existing) > 1:
        raise ValueError("duplicate finance route")
    if existing:
        before = routes.pop(existing[0])
        upstreams = before.get("handle", [{}])[0].get("upstreams", [])
        old = upstreams[0].get("dial", "") if len(upstreams) == 1 else ""
        if not old.endswith(":8765") or before != finance_route(tenant, old.removesuffix(":8765")):
            raise ValueError("finance route scope drift")
    index = next((i for i, route in enumerate(routes) if contains_proxy(route)), None)
    if index is None:
        raise ValueError("no ordinary OPS proxy found")
    routes.insert(index, node)
    return result


def transform_caddyfile(text, tenant, writer):
    validate(tenant, writer)
    starts = list(re.finditer(r"(?m)^ops\.nexus-reach\.com[ \t]*\{[ \t]*$", text))
    if len(starts) != 1:
        raise ValueError("exact product OPS site block required")
    start = starts[0].start()
    # Existing Caddyfile conventions use an unindented site closing brace; all
    # nested directives are indented. Never parse or rewrite another site.
    end_match = re.search(r"(?m)^\}[ \t]*$", text[starts[0].end():])
    if end_match is None:
        raise ValueError("site terminator missing")
    end = starts[0].end() + end_match.end()
    block = text[start:end]
    if BEGIN in block or END in block:
        if block.count(BEGIN) != 1 or block.count(END) != 1:
            raise ValueError("finance marker drift")
        first, last = block.index(BEGIN), block.index(END) + len(END)
        if last < first:
            raise ValueError("finance marker ordering drift")
        block = block[:first] + block[last:].removeprefix("\n")
    if "@domestic_commission_finance" in block:
        raise ValueError("unmanaged finance matcher already exists")
    anchor = re.search(r"(?m)^[ \t]+handle(?:[ \t]+[^\n{]+)?[ \t]*\{[ \t]*$", block)
    if anchor is None:
        raise ValueError("ordinary handle anchor missing")
    section = (BEGIN + "\n"
        "    @domestic_commission_finance {\n"
        "        path " + " ".join(PATH_HINTS) + "\n"
        "        path_regexp domestic_commission_finance " + PATTERN + "\n"
        "    }\n"
        "    handle @domestic_commission_finance {\n"
        "        reverse_proxy " + writer + ":8765 {\n"
        "            lb_try_duration 0s\n"
        "            header_down X-Ops-Finance-Slot " + writer + "\n"
        "            transport http {\n"
        "                keepalive off\n"
        "            }\n"
        "        }\n"
        "    }\n" + END + "\n")
    block = block[:anchor.start()] + section + block[anchor.start():]
    return text[:start] + block + text[end:]
