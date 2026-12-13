import data from './catalog.generated.json'
import type { HelpAnswer } from '../../lib/help'

export const helpCatalog = data
export type HelpArticle = typeof data.articles[number]
export const helpLink = (articleId: string, sectionId?: string) => `#help/${encodeURIComponent(articleId)}${sectionId ? `/${encodeURIComponent(sectionId)}` : ''}`
export function helpRoute(route: string) {
  const [, rawId, rawSection] = route.split('/')
  let articleId = 'getting-started', sectionId = ''
  try { articleId = decodeURIComponent(rawId || articleId); sectionId = decodeURIComponent(rawSection || '') } catch { /* invalid route shows the missing topic state */ articleId = '' }
  return { article: data.articles.find(article => article.id === articleId), sectionId }
}
export function helpSearch(question: string) {
  const normalized = question.toLocaleLowerCase().replace(/如何|怎么|什么|可以|请问|一个|帮助|我要|需要/g, ' ')
  const tokens = new Set<string>()
  for (const word of normalized.match(/[\p{L}\p{N}]+/gu) ?? []) {
    if (word.length < 2) continue
    tokens.add(word)
    const chars = [...word]
    for (let i = 0; i + 1 < chars.length; i++) tokens.add(chars.slice(i, i + 2).join(''))
  }
  return data.articles.flatMap(article => article.sections.map(section => {
    let score = 0
    for (const token of tokens) {
      if (`${article.title} ${section.title}`.toLocaleLowerCase().includes(token)) score += 5
      if (section.text.toLocaleLowerCase().includes(token)) score++
    }
    return { article, section, score }
  })).filter(hit => hit.score).sort((a, b) => b.score - a.score || `${a.article.id}#${a.section.id}`.localeCompare(`${b.article.id}#${b.section.id}`)).slice(0, 12)
}

export function checkedAnswer(value: HelpAnswer): HelpAnswer {
  if (value?.revision !== data.revision || !['answered', 'insufficient'].includes(value.status) || !Array.isArray(value.sources) || !Array.isArray(value.passages) || !Array.isArray(value.suggestions) || value.passages.length > 3 || (value.status === 'answered' && !value.passages.length) || (value.status === 'insufficient' && value.passages.length)) throw new Error('帮助答案或资料修订不匹配，请刷新后阅读原文。')
  for (const source of [...value.sources, ...value.suggestions]) {
    const article = data.articles.find(article => article.id === source.articleId)
    const section = article?.sections.find(section => section.id === source.sectionId)
    if (!section || source.id !== `${article!.id}#${section.id}` || source.text !== section.text || source.title !== `${article!.title} · ${section.title}`) throw new Error('帮助来源与当前资料不匹配，请阅读搜索原文。')
  }
  for (const passage of value.passages) {
    const source = value.sources.find(source => source.id === passage.sourceId)
    if (!source || typeof passage.quote !== 'string' || [...passage.quote].length < 8 || [...passage.quote].length > 1200 || !source.text.includes(passage.quote)) throw new Error('帮助答案没有可核对的原文依据，请阅读搜索结果。')
  }
  return value
}
