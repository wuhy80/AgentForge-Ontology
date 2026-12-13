export type SemanticRequest = { text: string; schemaIds: string[]; categoryId?: string; limit: number; mode: 'semantic' | 'hybrid' }
export type SemanticHit = { id: string; schemaId: string; schemaName: string; recordId: string; recordEtag: string; fieldId: string; fieldName: string; chunkIndex: number; text: string; score: number }
export type SemanticResult = { data: SemanticHit[]; mode: 'semantic' | 'hybrid'; hasMore: boolean }
export type KnowledgeAnswer = { answer: string; citations: SemanticHit[]; insufficient: boolean }
