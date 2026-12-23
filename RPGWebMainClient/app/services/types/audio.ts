
export type AudioTrack = {
  id: string;
  name: string;
  description?: string | null;
  url: string;
  duration?: number | null;
  file_size?: number | null;
  mime_type?: string | null;
  tags?: string[] | null;
  created_by?: string | null;
  created_at?: string | null;
  /** Заготовки трека: есть в списке и карточке трека, в связях экспозиций их нет. */
  presets?: AudioPreset[];
};

/** Заготовка трека: кусок файла от start_sec до end_sec, по кругу или один раз. */
export type AudioPreset = {
  id: string;
  audio_track_id: string;
  name: string;
  start_sec: number;
  end_sec: number | null;
  loop: boolean;
  volume: number;
  fade_in: number;
  fade_out: number;
  order_num: number;
};

export type AudioPresetPayload = {
  name?: string;
  start_sec?: number;
  end_sec?: number | null;
  loop?: boolean;
  volume?: number;
  order_num?: number;
};

export type AudioTrackCreateResult = AudioTrack;
export type AudioTrackUpdatePayload = {
  name?: string;
  description?: string | null;
  tags?: string[] | null;
};

export type ExposureAudioLink = {
  audio_track_id: string;
  volume: number;
  loop: boolean;
  fade_in: number;
  fade_out: number;
  order_num: number;
  /** Заготовка трека; без неё трек играет целиком. */
  preset_id?: string | null;
  preset?: AudioPreset | null;
  audio_track: AudioTrack;
};

export type ExposureAudioLinkPayload = {
  audio_track_id: string;
  volume?: number;
  loop?: boolean;
  fade_in?: number;
  fade_out?: number;
  order_num?: number;
  preset_id?: string | null;
};


export type AudioQueueReason = {
  type: 'exposure_applied';
  exposure_id: string;
  exposure_name: string;
  source_type: 'location' | 'story_beat';
  source_name: string;
  source_id: string;
  scene_name?: string | null;
  scene_id?: string | null;
};

export type AudioQueueEntry = {
  id: string;
  audio_track_id: string;
  track_name: string;
  track_url: string;
  track_duration?: number | null;
  volume: number;
  loop: boolean;
  fade_in: number;
  fade_out: number;
  added_at: string;        // ISO datetime
  /** Заготовка: играет кусок файла от start_sec до end_sec. Что играло, пишется в журнал стола. */
  preset_id?: string | null;
  preset_name?: string | null;
  start_sec?: number;
  end_sec?: number | null;
  reason: AudioQueueReason;
};


export type AudioPlayerState = {
  current_entry_id: string | null;
  playing: boolean;
  volume: number;
  position_sec: number;
  position_at: string | null;  // ISO datetime
  via?: 'web' | 'jitsi';
};
