export type HelpSource = { id: string; articleId: string; sectionId: string; title: string; text: string; digest: string }
export type HelpStatus = { revision: string; aiAvailable: boolean }
export type HelpAnswer = { revision: string; status: 'answered' | 'insufficient'; passages: { sourceId: string; quote: string }[]; sources: HelpSource[]; suggestions: HelpSource[] }
