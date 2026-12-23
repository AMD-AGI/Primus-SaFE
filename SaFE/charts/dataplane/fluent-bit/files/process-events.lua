local kept_labels = {
  ["training.kubeflow.org/replica-type"] = true,
  ["training.kubeflow.org/replica-index"] = true,
  ["leaderworkerset.sigs.k8s.io/worker-index"] = true,
  ["app.kubernetes.io/name"] = true,
}

local function trim_labels(pod)
  local labels = pod["pod_labels"]
  if type(labels) ~= "table" then
    return nil
  end
  local kept, any = {}, false
  for k, v in pairs(labels) do
    if kept_labels[k] or string.sub(k, 1, 12) == "primus-safe." then
      kept[k], any = v, true
    end
  end
  pod["pod_labels"] = any and kept or nil
  return labels["primus-safe.workload.id"]
end

function process_event(tag, timestamp, record)
  record["node_labels"] = nil
  for _, kind in ipairs({"process_exit", "process_tracepoint"}) do
    local event = record[kind]
    if type(event) == "table" then
      for _, who in ipairs({"process", "parent"}) do
        local p = event[who]
        if type(p) == "table" and type(p["pod"]) == "table" then
          local id = trim_labels(p["pod"])
          if kind == "process_exit" and who == "process" and id then
            record["workload_id"] = id
          end
        end
      end
    end
  end
  return 2, timestamp, record
end
