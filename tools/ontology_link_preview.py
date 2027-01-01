"""Check managed Link creation previews emitted by the platform adapters."""
import re

from tools.ontology_temporal import CARDINALITIES


def _indexes(cardinality, temporal, ordered):
    # Mirror Data's managedEdgeIndexes. Temporal uniqueness is enforced over
    # intervals, not with the static endpoint uniqueness constraints.
    suffix = ("valid_from", "id") if temporal else ()
    yield not temporal, ("source_id", "target_id", *suffix)
    yield False, ("target_id", "source_id", *suffix)
    if cardinality in ("1:1", "N:1"):
        yield not temporal, ("source_id", *suffix)
    if cardinality in ("1:1", "1:N"):
        yield not temporal, ("target_id", *suffix)
    if ordered:
        yield True, ("source_id", "order_key")


def creation_preview(statements, link):
    if not isinstance(statements, list) or not statements or any(
            not isinstance(s, str) or ";" in s for s in statements):
        return False
    create = statements[0]
    temporal, ordered = link.get("temporal", False), link.get("ordered", False)
    if (type(temporal) is not bool or type(ordered) is not bool or temporal and ordered
            or link.get("cardinality") not in CARDINALITIES
            or create.count("ON DELETE RESTRICT ON UPDATE RESTRICT") != 2):
        return False
    pg = re.fullmatch(r'CREATE TABLE (public\."af_l_[0-9a-f]{32}") \(.+\)', create)
    if not pg and (len(statements) != 1 or not re.fullmatch(
            r"CREATE TABLE `af_l_[0-9a-f]{32}` \(.+\) ENGINE=InnoDB ROW_FORMAT=DYNAMIC", create)):
        return False

    quote = '"' if pg else "`"
    time_type = "timestamp(6) with time zone" if pg else "datetime(6)"
    columns = (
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

    if not pg and not (ordered or temporal):
        return True
    expected = list(_indexes(link["cardinality"], temporal, ordered))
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
