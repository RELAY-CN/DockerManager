package kim.der.rcn.sfe.utils

import com.fasterxml.jackson.databind.ObjectMapper

/**
 *
 *
 * @date 2024/8/3 上午10:50
 * @author Dr (dr@der.kim)
 */
object JsonUtils {
    fun toJson(data: Any): String {
        return ObjectMapper().writeValueAsString(data)
    }
}