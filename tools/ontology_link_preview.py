"""Check managed Link creation previews emitted by the platform adapters."""
import hashlib
import json
import re

from tools.knowledge_base.client import ImportFailure
from tools.ontology_composition import composition_cardinality
from tools.ontology_temporal import CARDINALITIES
from tools.ontology_topology import topology_cardinality


def _indexes(cardinality, temporal, ordered, scoped):
    # Mirror Data's managedEdgeIndexes. Temporal uniqueness is enforced over
    # intervals, not with the static endpoint uniqueness constraints.
    suffix = ("valid_from", "id") if temporal else ()
    prefix = ("context_id",) if scoped else ()
    yield not temporal, (*prefix, "source_id", "target_id", *suffix)
    yield False, (*prefix, "target_id", "source_id", *suffix)
    if cardinality in ("1:1", "N:1"):
        yield not temporal, (*prefix, "source_id", *suffix)
    if cardinality in ("1:1", "1:N"):
        yield not temporal, (*prefix, "target_id", *suffix)
    if ordered:
        yield True, ("source_id", "order_key")
    if scoped:
        yield False, ("source_id",)
        yield False, ("target_id",)


def _endpoint_keys(create, link, quote, pg):
    # Match Data's tableName() for the actual destination schema IDs.
    for side in ("source", "target", "context"):
        identity = link.get(side + "SchemaId")
        if not identity:
            continue
        encoded = json.dumps(identity, ensure_ascii=False).encode()
        table = "af_s_" + hashlib.sha256(encoded).hexdigest()[:32]
        target = ("public." if pg else "") + quote + table + quote
        key = (f"FOREIGN KEY ({quote}tenant_id{quote},{quote}{side}_id{quote}) REFERENCES {target} "
               f"({quote}tenant_id{quote},{quote}id{quote}) ON DELETE RESTRICT ON UPDATE RESTRICT")
        if create.count(key) != 1:
            return False
    return True


def creation_preview(statements, link):
    if not isinstance(statements, list) or not statements or any(
            not isinstance(s, str) or ";" in s for s in statements):
        return False
    create = statements[0]
    try:
        topology = topology_cardinality(link) is not None
        composition = composition_cardinality(link) is not None
    except ImportFailure:
        return False
    scoped = "contextSchemaId" in link
    temporal, ordered = link.get("temporal", False), link.get("ordered", False)
    if (type(temporal) is not bool or type(ordered) is not bool or temporal and ordered
            or link.get("cardinality") not in CARDINALITIES
            or create.count("ON DELETE RESTRICT ON UPDATE RESTRICT") != 2 + int(scoped)):
        return False
    pg = re.fullmatch(r'CREATE TABLE (public\."af_l_[0-9a-f]{32}") \(.+\)', create)
    if not pg and (len(statements) != 1 or not re.fullmatch(
            r"CREATE TABLE `af_l_[0-9a-f]{32}` \(.+\) ENGINE=InnoDB ROW_FORMAT=DYNAMIC", create)):
        return False

    quote = '"' if pg else "`"
    # Composition cascade is an application-level operation. Both physical
    # foreign keys still use RESTRICT even when cascadeDeleteParts is enabled.
    if (topology or composition) and not _endpoint_keys(create, link, quote, pg):
        return False
    time_type = "timestamp(6) with time zone" if pg else "datetime(6)"
    columns = (
        ("context_id", scoped, 'character varying(36) COLLATE "C" NOT NULL' if pg
         else "char(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL"),
        ("edge_values", bool(link.get("properties")), "jsonb" if pg else "json NULL"),
        ("valid_from", temporal, time_type + " NOT NULL"),
        ("valid_to", temporal, time_type if pg else time_type + " NULL"),
        ("order_key", ordered, "bigint NOT NULL"),
    )
    for field, enabled, declaration in columns:
        marker = quote + field + quote
        if (create.count(marker + " ") != int(enabled)
                or enabled and f",{marker} {declaration}," not in create
                or not enabled and marker in create):
            return False

    if not pg and not (ordered or temporal or topology or composition):
        return True
    expected = list(_indexes(link["cardinality"], temporal, ordered, scoped))
    if pg:
        if len(statements) != len(expected) + 1:
            return False
        pattern = r'CREATE (UNIQUE )?INDEX "[a-z0-9_]+" ON ' + re.escape(pg[1]) + r' (\([a-z_",]+\))'
        matches = [re.fullmatch(pattern, s) for s in statements[1:]]
        if not all(matches):
            return False
        actual = [(bool(m[1]), m[2]) for m in matches]
    else:
        actual = [(bool(unique), keys) for unique, keys in
                  re.findall(r',(UNIQUE )?KEY `[a-z0-9_]+` (\([a-z_`,]+\))', create)]
    return actual == [(unique, "(" + ",".join(quote + col + quote for col in ("tenant_id", *cols)) + ")")
                      for unique, cols in expected]
