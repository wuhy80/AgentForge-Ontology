package execution

// These SDKs only collect an untrusted logical write plan. They have no data
// reader, generated record IDs, database handle, network client or credentials.
// Any SDK failure permanently poisons the invocation, even when user code
// catches the exception. Execution and Data still validate the entire plan.
const pythonDataSDK = `def __ontology_data_context():
    import math, re, types
    plan, links, deletes, keys = [], [], [], {}
    poisoned = False
    uuid = re.compile(r"^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")
    def require(condition):
        if not condition:
            raise ValueError("invalid data write plan")
    def identifier(value):
        require(type(value) is str and uuid.fullmatch(value) is not None)
        return value
    def values_copy(values):
        require(type(values) is dict)
        result = {}
        for key, value in values.items():
            identifier(key)
            require(value is None or type(value) in (str, bool, int) or type(value) is float and math.isfinite(value))
            result[key] = value
        return result
    def etag(value, required):
        require(type(value) is str)
        if not value and not required:
            return value
        require(len(value) > 2 and value[0] == '"' and value[-1] == '"' and all(ord(ch) >= 33 and ord(ch) != 127 and ch != '"' for ch in value[1:-1]))
        return value
    def match_copy(match):
        require(type(match) is dict)
        if "id" in match:
            require(set(match) == {"id"})
            return {"id": identifier(match["id"])}
        require(set(match) == {"indexId", "values"} and len(match["values"]) > 0)
        return {"indexId": identifier(match["indexId"]), "values": values_copy(match["values"])}
    def refs_copy(refs, values, match):
        require(type(refs) is dict)
        result = {}
        for field, ref in refs.items():
            identifier(field)
            require(field not in values and field not in match.get("values", {}))
            require(type(ref) is dict and set(ref) == {"clientKey"})
            key = ref["clientKey"]
            require(type(key) is str and keys.get(key) in ("create", "upsert"))
            result[field] = {"clientKey": key}
        return result
    def stage(operation, schema, item, policy="check"):
        nonlocal poisoned
        try:
            require(not poisoned and len(keys) < 100)
            identifier(schema)
            require(type(item) is dict)
            allowed = {"create": {"clientKey", "values", "valueRefs"}, "update": {"clientKey", "id", "values", "valueRefs", "ifMatch"}, "delete": {"clientKey", "id", "ifMatch"}, "upsert": {"clientKey", "match", "values", "valueRefs", "ifMatch"}}[operation]
            require(set(item).issubset(allowed))
            key = item.get("clientKey")
            require(type(key) is str and 0 < len(key.encode("utf-8")) <= 128 and all(ord(ch) >= 32 and not 127 <= ord(ch) <= 159 for ch in key) and key not in keys)
            out = {"schemaId": schema, "operation": operation, "clientKey": key}
            if operation != "delete":
                require("values" in item or bool(item.get("valueRefs")))
                out["values"] = values_copy(item.get("values", {}))
            if operation in ("update", "delete"):
                out["id"] = identifier(item["id"])
                out["ifMatch"] = etag(item["ifMatch"], True)
            if operation == "upsert":
                require(policy in ("check", "overwrite"))
                out["match"] = match_copy(item["match"])
                out["conflictPolicy"] = policy
                token = etag(item.get("ifMatch", ""), False)
                if token:
                    out["ifMatch"] = token
            if "valueRefs" in item:
                refs = refs_copy(item["valueRefs"], out["values"], out.get("match", {}))
                if refs:
                    out["valueRefs"] = refs
            plan.append(out)
            keys[key] = operation
        except BaseException:
            poisoned = True
            raise
    def bulk(operation, schema, items, policy="check"):
        nonlocal poisoned
        try:
            require(type(items) is list and 0 < len(items) <= 100 and len(keys) + len(items) <= 100)
            for item in items:
                stage(operation, schema, item, policy)
        except BaseException:
            poisoned = True
            raise
    def endpoint(value):
        require(type(value) is dict)
        if set(value) == {"id"}:
            return {"id": identifier(value["id"])}
        require(set(value) == {"clientKey"} and type(value["clientKey"]) is str and keys.get(value["clientKey"]) in ("create", "upsert"))
        return {"clientKey": value["clientKey"]}
    def link_key(link_id, key):
        require(not poisoned and len(keys) < 100)
        identifier(link_id)
        require(type(key) is str and 0 < len(key.encode("utf-8")) <= 128 and all(ord(ch) >= 32 and not 127 <= ord(ch) <= 159 for ch in key) and key not in keys)
        return {"linkId": link_id, "clientKey": key}
    def validity_copy(value):
        if value is None:
            return {}
        require(type(value) is dict and set(value).issubset({"validFrom", "validTo"}) and "validFrom" in value)
        require(type(value["validFrom"]) is str and len(value["validFrom"]) > 0)
        if "validTo" in value:
            require(type(value["validTo"]) is str)
        return dict(value)
    class Data:
        def __getattr__(self, name):
            nonlocal poisoned
            poisoned = True
            raise AttributeError("unsupported data operation")
        def create(self, schema_id, values, client_key, value_refs=None):
            stage("create", schema_id, {"values": values, "clientKey": client_key, **({"valueRefs": value_refs} if value_refs is not None else {})})
        def update(self, schema_id, id, values, if_match, client_key, value_refs=None):
            stage("update", schema_id, {"id": id, "values": values, "ifMatch": if_match, "clientKey": client_key, **({"valueRefs": value_refs} if value_refs is not None else {})})
        def delete(self, schema_id, id, if_match, client_key):
            stage("delete", schema_id, {"id": id, "ifMatch": if_match, "clientKey": client_key})
        def upsert(self, schema_id, match, values, if_match, client_key, conflict_policy="check", value_refs=None):
            stage("upsert", schema_id, {"match": match, "values": values, "ifMatch": if_match, "clientKey": client_key, **({"valueRefs": value_refs} if value_refs is not None else {})}, conflict_policy)
        def create_link(self, link_id, source, target, client_key, validity=None):
            links.append({**link_key(link_id, client_key), "source": endpoint(source), "target": endpoint(target), **validity_copy(validity)})
            keys[client_key] = "link"
        def delete_link(self, link_id, id, if_match, client_key):
            deletes.append({**link_key(link_id, client_key), "id": identifier(id), "ifMatch": etag(if_match, True)})
            keys[client_key] = "link"
        def bulk_create(self, schema_id, items):
            bulk("create", schema_id, items)
        def bulk_update(self, schema_id, items):
            bulk("update", schema_id, items)
        def bulk_delete(self, schema_id, items):
            bulk("delete", schema_id, items)
        def bulk_upsert(self, schema_id, items, conflict_policy="check"):
            bulk("upsert", schema_id, items, conflict_policy)
    def guard(method):
        def invoke(*args, **kwargs):
            nonlocal poisoned
            try:
                return method(*args, **kwargs)
            except BaseException:
                poisoned = True
                raise
        return invoke
    for name in ("create", "update", "delete", "upsert", "bulk_create", "bulk_update", "bulk_delete", "bulk_upsert", "create_link", "delete_link"):
        setattr(Data, name, guard(getattr(Data, name)))
    def finish(output):
        require(not poisoned)
        require(type(output) is dict and all(type(key) is str for key in output))
        for value in output.values():
            require(value is None or type(value) in (str, bool, int) or type(value) is float and math.isfinite(value))
        return {"output": output, "operations": plan, "links": links, "linkDeletes": deletes}
    return types.SimpleNamespace(data=Data()), finish
`

// This code executes inside the VM. Only JSON strings and booleans cross the
// host/VM interface; SDK functions never carry Node's Function constructor.
const javascriptDataSDK = `
const __ontologyWriteState = (() => {
  let poisoned = false;
  const plan = [], links = [], deletes = [], keys = new Map();
  const require = value => { if (!value) throw new Error('invalid data write plan'); };
  const identifier = value => { require(typeof value === 'string' && /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/.test(value)); return value; };
  const object = value => {
    require(value !== null && typeof value === 'object' && [null,Object.prototype].includes(Object.getPrototypeOf(value)));
    const out = Object.create(null);
    for (const key of Reflect.ownKeys(value)) {
      const d = Object.getOwnPropertyDescriptor(value,key);
      require(typeof key === 'string' && d && d.enumerable && Object.hasOwn(d,'value'));
      out[key] = d.value;
    }
    return out;
  };
  const values = value => {
    const out = object(value);
    for (const key of Object.keys(out)) {
      identifier(key);
      const v = out[key];
      require(v === null || typeof v === 'string' || typeof v === 'boolean' || typeof v === 'number' && Number.isFinite(v));
    }
    return out;
  };
  const etag = (value,required) => { require(typeof value === 'string'); if (value === '' && !required) return value; require(/^"[^"\x00-\x20\x7f]+"$/.test(value)); return value; };
  const match = value => {
    const v = object(value), ks = Object.keys(v);
    if (Object.hasOwn(v,'id')) { require(ks.length === 1); return {id:identifier(v.id)}; }
    require(ks.length === 2 && Object.hasOwn(v,'indexId') && Object.hasOwn(v,'values'));
    const copied = values(v.values); require(Object.keys(copied).length > 0);
    return {indexId:identifier(v.indexId),values:copied};
  };
  const refs = (value,literals,selector) => {
    const out = Object.create(null);
    for (const [field,valueRef] of Object.entries(object(value))) {
      identifier(field);
      require(!Object.hasOwn(literals,field) && !Object.hasOwn(selector.values ?? {},field));
      const ref = object(valueRef);
      require(Object.keys(ref).length === 1 && Object.hasOwn(ref,'clientKey') && typeof ref.clientKey === 'string' && ['create','upsert'].includes(keys.get(ref.clientKey)));
      out[field] = {clientKey:ref.clientKey};
    }
    return out;
  };
  const stage = (operation,schema,item,policy='check') => {
    try {
      require(!poisoned && keys.size < 100); identifier(schema);
      const v = object(item), allowed = {create:['clientKey','values','valueRefs'],update:['clientKey','id','values','valueRefs','ifMatch'],delete:['clientKey','id','ifMatch'],upsert:['clientKey','match','values','valueRefs','ifMatch']}[operation];
      require(Object.keys(v).every(key => allowed.includes(key)));
      require(typeof v.clientKey === 'string' && v.clientKey.length > 0 && !/[\x00-\x1f\x7f-\x9f]/.test(v.clientKey) && encodeURIComponent(v.clientKey).replace(/%[A-F\d]{2}/gi,'x').length <= 128 && !keys.has(v.clientKey));
      const out = {schemaId:schema,operation,clientKey:v.clientKey};
      if (operation !== 'delete') { require(Object.hasOwn(v,'values') || Object.keys(object(v.valueRefs)).length > 0); out.values = values(Object.hasOwn(v,'values') ? v.values : {}); }
      if (operation === 'update' || operation === 'delete') { out.id=identifier(v.id); out.ifMatch=etag(v.ifMatch,true); }
      if (operation === 'upsert') { require(policy === 'check' || policy === 'overwrite'); out.match=match(v.match); out.conflictPolicy=policy; const token=etag(v.ifMatch ?? '',false); if(token) out.ifMatch=token; }
      if (Object.hasOwn(v,'valueRefs')) { const copied=refs(v.valueRefs,out.values,out.match ?? {}); if(Object.keys(copied).length > 0) out.valueRefs=copied; }
      plan.push(out); keys.set(v.clientKey,operation);
    } catch (failure) { poisoned=true; throw failure; }
  };
  const bulk = (operation,schema,items,policy='check') => {
    try { require(Array.isArray(items) && items.length > 0 && items.length <= 100 && keys.size+items.length <= 100); for(const item of items) stage(operation,schema,item,policy); }
    catch(failure) { poisoned=true; throw failure; }
  };
  const endpoint = value => {
    const v = object(value);
    require(Object.keys(v).length === 1);
    if (Object.hasOwn(v,'id')) return {id:identifier(v.id)};
    require(Object.hasOwn(v,'clientKey') && ['create','upsert'].includes(keys.get(v.clientKey)));
    return {clientKey:v.clientKey};
  };
  const link = (target,linkId,clientKey,fields) => {
    try {
      require(!poisoned && keys.size < 100);
      identifier(linkId);
      require(typeof clientKey === 'string' && clientKey.length > 0 && !/[\x00-\x1f\x7f-\x9f]/.test(clientKey) && encodeURIComponent(clientKey).replace(/%[A-F\d]{2}/gi,'x').length <= 128 && !keys.has(clientKey));
      target.push({linkId,clientKey,...fields()}); keys.set(clientKey,'link');
    } catch (failure) { poisoned=true; throw failure; }
  };
  const validity = value => {
    const out = object(value);
    require(Object.keys(out).every(key => ['validFrom','validTo'].includes(key)) && typeof out.validFrom === 'string' && out.validFrom.length > 0 && (out.validTo === undefined || typeof out.validTo === 'string'));
    return out;
  };
  const data = Object.freeze({
    create(schema,values,clientKey,valueRefs={}) { stage('create',schema,{values,clientKey,valueRefs}); },
    update(schema,id,values,ifMatch,clientKey,valueRefs={}) { stage('update',schema,{id,values,ifMatch,clientKey,valueRefs}); },
    delete(schema,id,ifMatch,clientKey) { stage('delete',schema,{id,ifMatch,clientKey}); },
    upsert(schema,match,values,ifMatch,clientKey,conflictPolicy='check',valueRefs={}) { stage('upsert',schema,{match,values,ifMatch,clientKey,valueRefs},conflictPolicy); },
    create_link(linkId,source,target,clientKey,time) { link(links,linkId,clientKey,()=>({source:endpoint(source),target:endpoint(target),...(time === undefined ? {} : validity(time))})); },
    delete_link(linkId,id,ifMatch,clientKey) { link(deletes,linkId,clientKey,()=>({id:identifier(id),ifMatch:etag(ifMatch,true)})); },
    bulk_create(schema,items) { bulk('create',schema,items); },
    bulk_update(schema,items) { bulk('update',schema,items); },
    bulk_delete(schema,items) { bulk('delete',schema,items); },
    bulk_upsert(schema,items,conflictPolicy='check') { bulk('upsert',schema,items,conflictPolicy); }
  });
  const checkedData = new Proxy(data,{get(target,key,receiver) { if (!Reflect.has(target,key)) { poisoned=true; throw new Error('unsupported data operation'); } return Reflect.get(target,key,receiver); }});
  return Object.freeze({context:Object.freeze({data:checkedData}),finish(outputJSON) { require(!poisoned); return JSON.stringify({output:JSON.parse(outputJSON),operations:plan,links,linkDeletes:deletes}); }});
})();
`
