package repository

// The rejected meaning follows current ownership, not a merged source's retained historical parent.
// Merged source vocabulary is included separately only when its resolved survivor is rejected.
// Every caller binds the scoped run ID as $1 and the removal roots as $2.
const removedTopicSubtreeSQL = `
 SELECT node.id FROM taxonomy_nodes node WHERE node.run_id=$1 AND node.id=ANY($2::uuid[])
 AND NOT EXISTS (SELECT 1 FROM taxonomy_topic_redirects redirect
   WHERE redirect.run_id=$1 AND redirect.source_topic_id=node.id)
 UNION
 SELECT child.id FROM taxonomy_nodes child JOIN removed_subtree parent ON child.parent_id=parent.id
 WHERE child.run_id=$1 AND NOT EXISTS (SELECT 1 FROM taxonomy_topic_redirects redirect
   WHERE redirect.run_id=$1 AND redirect.source_topic_id=child.id)
`
