import unittest

from tools.ontology_link_preview import creation_preview


def preview(pg, temporal, properties):
    table = "af_l_" + "a" * 32
    quote = '"' if pg else "`"
    target = ("public." if pg else "") + quote + table + quote
    parts = ["id int"]
    indexes = []
    if temporal:
        if pg:
            parts.extend(['"valid_from" timestamp(6) with time zone NOT NULL',
                          '"valid_to" timestamp(6) with time zone'])
        else:
            parts.extend(["`valid_from` datetime(6) NOT NULL", "`valid_to` datetime(6) NULL"])
    else:
        parts.append(f"{quote}order_key{quote} bigint NOT NULL")
    if properties:
        parts.append('"edge_values" jsonb' if pg else "`edge_values` json NULL")
    for key, fields in [("pair", "source_id,target_id"), ("reverse", "target_id,source_id"),
                        ("source", "source_id"), ("target", "target_id"), ("order", "source_id,order_key")]:
        if temporal and key == "order":
            continue
        unique = "" if temporal or key == "reverse" else "UNIQUE "
        fields = "tenant_id," + fields + (",valid_from,id" if temporal else "")
        columns = ",".join(quote + col + quote for col in fields.split(","))
        if pg:
            indexes.append(f'CREATE {unique}INDEX "{table}_edge_{key}" ON {target} ({columns})')
        else:
            parts.append(f"{unique}KEY `edge_{key}` ({columns})")
    parts += ["FOREIGN KEY (...) REFERENCES ... ON DELETE RESTRICT ON UPDATE RESTRICT"] * 2
    suffix = "" if pg else " ENGINE=InnoDB ROW_FORMAT=DYNAMIC"
    return [f"CREATE TABLE {target} ({','.join(parts)}){suffix}", *indexes]


def static_preview(pg, scoped, cardinality, composition=False, properties=True):
    table = "af_l_" + "a" * 32
    q = '"' if pg else "`"
    prefix = "public." if pg else ""
    target = prefix + q + table + q
    fields = ["id int"]
    if properties:
        fields.append('"edge_values" jsonb' if pg else "`edge_values` json NULL")
    if scoped:
        fields.append('"context_id" character varying(36) COLLATE "C" NOT NULL' if pg
                      else "`context_id` char(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL")
    scope = "tenant_id,context_id," if scoped else "tenant_id,"
    keys = [("pair", True, scope + "source_id,target_id"), ("reverse", False, scope + "target_id,source_id")]
    if cardinality == "1:1":
        keys.append(("source", True, scope + "source_id"))
    if cardinality in ("1:N", "1:1"):
        keys.append(("target", True, scope + "target_id"))
    if scoped:
        keys.extend([("source_fk", False, "tenant_id,source_id"), ("target_fk", False, "tenant_id,target_id")])
    indexes = []
    for name, unique, columns in keys:
        cols = ",".join(q + col + q for col in columns.split(","))
        kind = "UNIQUE " if unique else ""
        if pg:
            indexes.append(f'CREATE {kind}INDEX "{table}_edge_{name}" ON {target} ({cols})')
        else:
            fields.append(f"{kind}KEY `edge_{name}` ({cols})")
    for side in (["source", "target", "context"] if scoped else ["source", "target"]):
        other = side == "context" or composition and side == "target"
        key = "2e543a502d97d3080df6611378d8c52c" if other else "0f61677887e8c665271ec70d4b9e1881"
        fields.append(f"FOREIGN KEY ({q}tenant_id{q},{q}{side}_id{q}) REFERENCES {prefix}{q}af_s_{key}{q} "
                      f"({q}tenant_id{q},{q}id{q}) ON DELETE RESTRICT ON UPDATE RESTRICT")
    suffix = "" if pg else " ENGINE=InnoDB ROW_FORMAT=DYNAMIC"
    return [f"CREATE TABLE {target} ({','.join(fields)}){suffix}", *indexes]


def topology_preview(pg, scoped, tree):
    return static_preview(pg, scoped, "1:N" if tree else "N:M")


class LinkPreviewTests(unittest.TestCase):
    def test_composition_keeps_restrict_and_owner_uniqueness(self):
        for pg in (True, False):
            for card in ("1:N", "1:1"):
                for props in (True, False):
                    link = dict(composition=True, cardinality=card, sourceSchemaId="node", targetSchemaId="scope",
                                onDelete="restrict", storageBinding={"mode": "managed"},
                                properties=[{"name": "备注"}] if props else [])
                    sql = static_preview(pg, False, card, composition=True, properties=props)
                    for required in (True, False):
                        for cascade in (True, False):
                            link.update(requiredOwner=required, cascadeDeleteParts=cascade)
                            self.assertTrue(creation_preview(sql, link))
                    self.assertFalse(creation_preview([s.replace("ON DELETE RESTRICT", "ON DELETE CASCADE")
                                                       for s in sql], link))
                    self.assertFalse(creation_preview([s.replace("UNIQUE ", "") for s in sql], link))
                    self.assertFalse(creation_preview(static_preview(pg, False, card, True, not props), link))
                    for change in (dict(targetSchemaId="node"), dict(sourceSchemaId="scope"), dict(ordered=True),
                                   dict(cascadeDeleteParts="true"), dict(requiredOwner=1),
                                   dict(composition=False, requiredOwner=True),
                                   dict(cardinality="N:M"), dict(cardinality="1:1" if card == "1:N" else "1:N")):
                        with self.subTest(change=change, pg=pg, card=card):
                            self.assertFalse(creation_preview(sql, dict(link, **change)))

    def test_topology_indexes_and_foreign_keys(self):
        for pg in (True, False):
            for tree in (True, False):
                for scoped in (True, False):
                    with self.subTest(pg=pg, tree=tree, scoped=scoped):
                        link = dict(sourceSchemaId="node", targetSchemaId="node", onDelete="restrict",
                                    topology="tree" if tree else "dag", cardinality="1:N" if tree else "N:M",
                                    properties=[{"name": "备注"}], storageBinding={"mode": "managed"})
                        if scoped:
                            link["contextSchemaId"] = "scope"
                        sql = topology_preview(pg, scoped, tree)
                        self.assertTrue(creation_preview(sql, link))
                        self.assertFalse(creation_preview(topology_preview(pg, not scoped, tree), link))
                        self.assertFalse(creation_preview(topology_preview(pg, scoped, not tree), link))
                        self.assertFalse(creation_preview(sql, dict(link, contextSchemaId="wrong")))
                        self.assertFalse(creation_preview(sql, dict(link, targetSchemaId="wrong")))
                        self.assertFalse(creation_preview(sql, dict(link, temporal=True)))
                        if scoped:
                            self.assertFalse(creation_preview([s.replace("context_id", "other_id") for s in sql], link))
                            self.assertFalse(creation_preview([s.replace("36", "35") for s in sql], link))

    def test_features_columns_and_index_order(self):
        for pg in (False, True):
            for temporal in (False, True):
                for properties in (False, True):
                    link = dict(temporal=temporal, ordered=not temporal, cardinality="1:1",
                                properties=[{"name": "备注"}] if properties else [])
                    sql = preview(pg, temporal, properties)
                    with self.subTest(pg=pg, temporal=temporal, properties=properties):
                        self.assertTrue(creation_preview(sql, link))
                        self.assertFalse(creation_preview(sql, dict(link, cardinality="1:N")))
                        self.assertFalse(creation_preview(sql, dict(link, temporal=True, ordered=True)))
                        self.assertFalse(creation_preview(sql, dict(link, temporal=False, ordered=False)))
                        self.assertFalse(creation_preview(preview(pg, temporal, not properties), link))
                        self.assertFalse(creation_preview([*sql, "DROP TABLE x"], link))
                        for before, after in ([("valid_from", "valid_to"), ("(6)", "(3)")] if temporal
                                              else [("bigint", "int"), ("UNIQUE ", "")]):
                            self.assertFalse(creation_preview([s.replace(before, after) for s in sql], link))

    def test_temporal_many_to_many_must_not_enforce_static_uniqueness(self):
        sql = preview(True, True, False)[:3]
        link = dict(temporal=True, cardinality="N:M")
        self.assertTrue(creation_preview(sql, link))
        sql[1] = sql[1].replace("CREATE INDEX", "CREATE UNIQUE INDEX")
        self.assertFalse(creation_preview(sql, link))
