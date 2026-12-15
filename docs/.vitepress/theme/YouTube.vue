<script setup lang="ts">
import { nextTick, ref } from 'vue'
import { withBase } from 'vitepress'

const props = defineProps<{
  id: string
  title: string
  poster: string
  caption?: string
}>()

const playing = ref(false)
const frame = ref<HTMLIFrameElement>()

async function play(event: MouseEvent) {
  if (event.ctrlKey || event.metaKey || event.shiftKey || event.button !== 0) return
  event.preventDefault()
  playing.value = true
  await nextTick()
  frame.value?.focus()
}
</script>

<template>
  <figure class="youtube">
    <iframe
      v-if="playing"
      ref="frame"
      :src="`https://www.youtube-nocookie.com/embed/${props.id}?autoplay=1&rel=0`"
      :title="props.title"
      allow="autoplay; encrypted-media; picture-in-picture; fullscreen"
      allowfullscreen
    />
    <a v-else :href="`https://www.youtube.com/watch?v=${props.id}`" @click="play">
      <img :src="withBase(props.poster)" alt="" width="1280" height="720" loading="lazy" decoding="async" />
      <span class="youtube__play" aria-hidden="true" />
      <span class="visually-hidden">Play the video: {{ props.title }}</span>
    </a>
    <figcaption v-if="caption">{{ caption }}</figcaption>
  </figure>
</template>

<style scoped>
.youtube {
  margin: 20px 0;
}

.youtube a,
.youtube iframe {
  display: block;
  position: relative;
  width: 100%;
  aspect-ratio: 16 / 9;
  border: 1px solid var(--vp-c-divider);
  border-radius: 8px;
  overflow: hidden;
  background: var(--vp-c-bg-alt);
}

.youtube img {
  width: 100%;
  height: 100%;
  object-fit: cover;
}

.youtube__play {
  position: absolute;
  top: 50%;
  left: 50%;
  width: 72px;
  height: 52px;
  transform: translate(-50%, -50%);
  border-radius: 14px;
  background: rgb(12 26 33 / 0.82);
  transition: background-color 0.15s ease;
}

.youtube__play::after {
  content: '';
  position: absolute;
  top: 50%;
  left: 54%;
  transform: translate(-50%, -50%);
  border-style: solid;
  border-width: 12px 0 12px 20px;
  border-color: transparent transparent transparent #fff;
}

.youtube a:hover .youtube__play,
.youtube a:focus-visible .youtube__play {
  background: var(--vp-c-brand-1);
}

.youtube figcaption {
  margin-top: 8px;
  font-size: 14px;
  line-height: 1.5;
  color: var(--vp-c-text-2);
}
</style>
