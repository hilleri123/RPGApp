// -------- Todo --------

export type TodoElementType =
  | 'location' | 'scene' | 'npc' | 'item' | 'story_beat'
  | 'scene_exposure' | 'character' | 'map_polygon' | 'counter' | 'note' 
  | 'audio_track' | 'scenario' | 'other';

export type TodoPriority = 'low' | 'medium' | 'high';

/** Объект, сделанный по комментарию. */
export interface TodoLink {
  kind: 'locations' | 'npcs' | 'items' | 'characters' | 'notes' | 'expositions';
  id: string;
  name: string;
  /** Есть только у заготовки сцены: она открывается внутри локации. */
  location_id: string | null;
}

export interface ScenarioTodo {
  id: string;
  scenario_id: string;
  element_type: TodoElementType;
  element_id: string | null;
  element_name: string | null;
  text: string;
  note: string | null;
  priority: TodoPriority;
  is_done: boolean;
  done_at: string | null;
  done_by: string | null;
  page_url: string | null;
  screenshot_url: string | null;
  /** Ответ исполнителя, обычно ИИ. */
  answer: string | null;
  links: TodoLink[];
  created_at: string;
  updated_at: string;
}

export interface TodoCreate {
  element_type: TodoElementType;
  element_id?: string | null;
  element_name?: string | null;
  text: string;
  note?: string | null;
  priority?: TodoPriority;
  page_url?: string | null;
}

export interface TodoPatch {
  element_type?: TodoElementType;
  element_id?: string | null;
  element_name?: string | null;
  text?: string;
  note?: string | null;
  priority?: TodoPriority;
  is_done?: boolean;
}